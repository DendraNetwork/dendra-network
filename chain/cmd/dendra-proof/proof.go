package main

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

type counter map[string]int
type set map[string]bool

func concentration(c counter, unit string) object {
	ids := slices.SortedFunc(maps.Keys(c), func(a, b string) int {
		if c[a] != c[b] {
			return c[b] - c[a]
		}
		return strings.Compare(a, b)
	})
	total := 0
	for _, n := range c {
		total += n
	}
	top := []object{}
	var share, k, reason any
	held := 0
	grouped := false
	for i, id := range ids {
		n := c[id]
		if i < 10 {
			top = append(top, object{"id": id, "count": n, "share_bps": n * 10000 / total})
		}
		if i == 0 {
			share = top[0]["share_bps"]
		}
		if held*2 <= total {
			held += n
			grouped = grouped || (unit == "operator addresses" && id == "(not in the registry)")
			if held*2 > total {
				if grouped {
					reason = "the holders needed include several the registry no longer lists, counted as one"
				} else {
					k = i + 1
				}
			}
		}
	}
	d := object{"total": total, "distinct": len(ids), "top": top, "top_share_bps": share}
	if unit != "" {
		d["nakamoto"] = k
		d["nakamoto_reason"] = reason
		d["nakamoto_over_bps"] = 5000
		d["nakamoto_unit"] = unit
	}
	return d
}

// transparency says how the work is spread. The chain erases the sealed votes of a jury when its audit ends
// (x/jobs/keeper/audit_round.go), so who posted the verdicts is not known, and the time to a verdict is not kept.
func transparency(jobs []job, members []member, known bool, h int64, timed int, timing bool) object {
	served, models := counter{}, counter{}
	for _, j := range jobs {
		if j.miner != "" {
			served[j.miner]++
			models[first(j.model, "(none named)")]++
		}
	}
	out := object{"read_at_height": positive(h), "jobs_by_miner": concentration(served, "miner ids"), "jobs_by_operator": nil,
		"verdicts_by_judge": nil, "verdicts_by_operator": nil, "requests_by_model": concentration(models, ""), "dispute_to_verdict": nil}
	if known {
		operators := map[string]string{}
		for _, m := range members {
			operators[m.id] = m.operator
		}
		spread := counter{}
		for id, n := range served {
			spread[first(operators[id], "(not in the registry)")] += n
		}
		out["jobs_by_operator"] = concentration(spread, "operator addresses")
	}
	// The REST-only image has no command-line resolution history.
	if timing {
		out["dispute_to_verdict"] = object{"audits": timed, "timed": 0, "median_blocks": nil, "unit": "blocks"}
	}
	return out
}

func classify(markers []string) string {
	has := func(k string) bool { return slices.Contains(markers, k) }
	if has("disputed") {
		switch {
		case !has("resolved"):
			return "audit_pending"
		case has("noquorum"):
			return "resolved_no_quorum"
		case has("quorum"):
			return "resolved_by_quorum"
		case has("adjudicated"):
			return "resolved_by_adjudication"
		case has("unwound"):
			return "resolved_unwound"
		default:
			return "resolved_unmarked"
		}
	}
	if has("resolved") && has("unwound") {
		return "undisputed_unwound"
	}
	return ""
}

type deferred struct {
	opened int64
	ids    []string
}

func (r *reader) deferred(ctx context.Context, h int64) *deferred {
	timeout := int64(60)
	if h > 0 {
		timeout = 5
	}
	d := r.restDoc(ctx, jobsPath+"audit_deferred", h, timeout)
	if d == nil {
		return nil
	}
	n, ok := number(d["audits_opened"])
	if !ok && d["audits_opened"] != nil {
		return nil
	}
	values, ok := rows(d["job_ids"])
	if !ok {
		return nil
	}
	ids := []string{}
	for _, x := range values {
		id, ok := x.(string)
		if !ok {
			return nil
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return &deferred{n, ids}
}

func (s *service) build(ctx context.Context) (object, string) {
	pinned := s.pinsMainnet()
	private := pinned && s.socket != ""
	for attempt := 0; attempt < 2; attempt++ {
		var before *deferred
		if !private {
			before = s.reader.deferred(ctx, 0)
		}
		listed, err := s.jobsHead(ctx)
		if err != "" {
			return nil, err
		}
		var pin int64
		if pinned {
			pin = listed
		}
		jobs := s.listJobs(ctx, pin)
		if jobs == nil {
			return nil, "list-job unreadable or incomplete"
		}
		h, epoch, network, ok := s.reader.head(ctx, 60)
		if !ok {
			return nil, "refresh failed (ValueError)"
		}
		if (pinned || s.chainID != "") && !s.acceptsChain(network) {
			if pinned {
				return nil, "RPC does not report the mainnet after the job listing"
			}
			return nil, "RPC does not report the configured chain after the job listing"
		}
		at := s.now().Unix()
		tip := h
		var counterHeight int64
		if private {
			tip = listed
			counterHeight = listed
		}
		origin := s.readOrigins(ctx, jobs, listed, tip)
		after := s.reader.deferred(ctx, counterHeight)
		var reason string
		switch {
		case after == nil:
			reason = "audits_opened unreadable"
		case private:
		case before == nil:
			reason = "counter unread before the listing"
		case before.opened != after.opened || !slices.Equal(slices.Compact(before.ids), slices.Compact(slices.Clone(after.ids))):
			if attempt == 0 {
				continue
			}
			reason = "the chain moved during the read"
		}
		if !pinned {
			listed = h
		}
		doc, without, timed := summarize(jobs, after, origin, reason, listed)
		members, known := s.registry(ctx, pin)
		params := obj(s.reader.restDoc(ctx, jobsPath+"params", pin, 5)["params"])
		if pinned {
			s.examine(ctx, members, params, listed)
		}
		if private {
			doc["audit_health"] = s.auditHealth(ctx, jobs, listed, without, members, known, params)
		}
		doc["pools"] = s.reader.pools(ctx)
		doc["vrf"] = s.reader.seed(ctx)
		doc["held"] = s.held(ctx)
		doc["transparency"] = transparency(jobs, members, known, h, timed, s.timing != 0)
		bps, read := feeSettings(params)
		var credited []*earned
		doc["credits"], credited = credits(jobs, bps, read, listed)
		if pinned {
			doc["miners"] = census(members, known, params, listed)
			if known {
				doc[rowsKey] = minerList(members, credited)
			}
		}
		doc["height"] = positive(h)
		doc["chain"] = chainBlock(h, epoch, at, s.stale)
		doc["generated_at"] = s.now().Unix()
		return doc, ""
	}
	return nil, "list-job unreadable or incomplete"
}

// latest keeps the ten rows of the most recent audits, oldest first. Job ids say nothing of the time.
func latest(rows []object) []object {
	slices.SortStableFunc(rows, func(a, b object) int { return cmp.Compare(a["audit_height"].(uint64), b["audit_height"].(uint64)) })
	return rows[max(0, len(rows)-10):]
}

func summarize(jobs []job, d *deferred, origin *unwinds, reason string, h int64) (object, set, int) {
	counts := counter{"audit_pending": 0, "resolved_by_quorum": 0, "resolved_no_quorum": 0, "resolved_by_adjudication": 0, "resolved_unwound": 0, "resolved_unmarked": 0}
	recent, slashes := []object{}, []object{}
	var sum big.Int
	var smallest, largest any
	audited, settled, clawed, vindicated, events := 0, 0, 0, 0, 0
	disputed, unwound := set{}, set{}
	for _, j := range jobs {
		mk := strings.Split(j.state, "+")
		if slices.Contains(mk, "paid") || slices.Contains(mk, "settled") {
			settled++
		}
		class := classify(mk)
		if class == "undisputed_unwound" {
			unwound[j.id] = true
		} else if class != "" {
			disputed[j.id] = true
			counts[class]++
			audited++
			if class == "resolved_by_quorum" {
				if smallest == nil || j.distinct < smallest.(uint64) {
					smallest = j.distinct
				}
				if j.voters > 0 {
					share := new(big.Int).Mul(new(big.Int).SetUint64(j.largest), big.NewInt(10000))
					share.Quo(share, new(big.Int).SetUint64(j.voters))
					if largest == nil || share.Cmp(largest.(*big.Int)) > 0 {
						largest = share
					}
				}
			}
			if class != "audit_pending" {
				if slices.Contains(mk, "clawed") {
					clawed++
				} else {
					vindicated++
				}
			}
			recent = append(recent, object{"audit_height": j.opened, "job_id": j.id, "state": j.state, "fee": j.fee, "distinct_voters": j.distinct})
		}
		for _, x := range j.slashes {
			events++
			sum.Add(&sum, new(big.Int).SetUint64(x.amount))
			slashes = append(slashes, object{"audit_height": j.opened, "job_id": j.id, "miner_id": x.miner, "amount": x.amount})
		}
	}
	part := object{"total": len(jobs), "settled": settled, "audited": audited, "clawed": clawed, "vindicated": vindicated, "distinct_voters_min": smallest,
		"max_operator_share_bps": largest, "deferred_no_jury": nil, "audits_opened": nil, "partition_ok": nil, "partition_bounds_ok": nil,
		"unwound_after_deferral": nil, "unwound_never_drawn": nil, "partition_unmeasured_reason": nil}
	for k, n := range counts {
		part[k] = n
	}
	wait := 0
	if d != nil {
		for _, id := range d.ids {
			if id != "" && !disputed[id] && !unwound[id] {
				wait++
			}
		}
		part["audits_opened"] = d.opened
		part["deferred_no_jury"] = wait
	}
	known := len(unwound) == 0 || origin != nil && origin.unknown == 0
	without := set{}
	if known {
		for id := range unwound {
			if !origin.never[id] {
				without[id] = true
			}
		}
		part["unwound_after_deferral"] = len(without)
		part["unwound_never_drawn"] = len(unwound) - len(without)
	}
	total := audited + wait + len(without)
	if reason == "" && d != nil {
		part["partition_bounds_ok"] = int64(audited+wait) <= d.opened && d.opened <= int64(audited+wait+len(unwound))
		if known {
			part["partition_ok"] = int64(total) == d.opened
		} else if origin == nil {
			reason = "unwind origin unreadable"
		} else {
			reason = fmt.Sprintf("unwind origin unreadable for %d job id(s)", origin.unknown)
		}
	}
	outcomes := object{"read_at_height": positive(h), "audits_opened": part["audits_opened"], "verified": nil, "refunded_no_verdict": nil,
		"no_quorum": nil, "in_progress": nil, "unknown": nil, "sum": nil, "sum_ok": nil, "unmeasured_reason": nil}
	verified := counts["resolved_by_quorum"] + counts["resolved_by_adjudication"]
	if reason != "" {
		part["partition_unmeasured_reason"] = reason
		outcomes["unmeasured_reason"] = reason
	} else {
		outcomes["sum"] = total
		outcomes["sum_ok"] = part["partition_ok"]
		if part["partition_ok"] == true {
			outcomes["verified"] = verified
			outcomes["refunded_no_verdict"] = counts["resolved_unwound"] + len(without)
			outcomes["no_quorum"] = counts["resolved_no_quorum"]
			outcomes["in_progress"] = wait + counts["audit_pending"]
			outcomes["unknown"] = counts["resolved_unmarked"]
		} else {
			outcomes["unmeasured_reason"] = "the classes do not add up to audits_opened"
		}
	}
	if part["partition_ok"] != true || origin == nil {
		without = nil
	}
	return object{"jobs": part, "audit_outcomes": outcomes, "audit_health": nil, "recent_audits": latest(recent),
		"slashes":     object{"events": events, "total_udndr": &sum, "recent": latest(slashes)},
		"_provenance": object{"claim": "Read-only on-chain data from REST and RPC.", "note": provenance}}, without, verified
}

func (r *reader) pools(ctx context.Context) object {
	d := r.restDoc(ctx, jobsPath+"pools", 0, 60)
	if v := field(d, "Pools", "pools"); v != nil {
		d = obj(v)
	}
	out := object{}
	for _, k := range []string{"minerPaid", "miner_paid", "validators", "team", "treasury", "minerLocked", "miner_locked"} {
		if v, ok := d[k]; ok {
			n, err := strconv.ParseUint(digits(v), 10, 64)
			if err != nil {
				return object{}
			}
			if n > 0 {
				out[strings.ReplaceAll(k, "_", "")] = n
			}
		}
	}
	return out
}

func (r *reader) seed(ctx context.Context) object {
	d := r.restDoc(ctx, jobsPath+"committee_seed_health", 0, 60)
	if d == nil {
		return nil
	}
	out := object{}
	for _, p := range [][3]string{{"source", "committee_seed_source", "committeeSeedSource"}, {"min", "committee_min_vrf_contributors", "committeeMinVrfContributors"},
		{"contributors", "latest_contributors", "latestContributors"}, {"power_bps", "contributor_power_bps", "contributorPowerBps"}, {"height", "current_height", "currentHeight"}, {"seed_height", "latest_seed_height", "latestSeedHeight"}} {
		v := field(d, p[1], p[2])
		n, ok := number(v)
		if !ok && v != nil {
			return nil
		}
		out[p[0]] = n
		if p[0] == "seed_height" {
			out[p[0]] = positive(n)
		}
	}
	present, _ := field(d, "has_recent_seed", "hasRecentSeed").(bool)
	out["has_seed"] = present
	return out
}

func (s *service) held(ctx context.Context) object {
	d := s.reader.restDoc(ctx, jobsPath+"held_summary", 0, 60)
	if s.params == nil || s.now().Sub(s.paramsAt) >= time.Minute {
		s.params = s.reader.restDoc(ctx, jobsPath+"params", 0, 60)
		if v, ok := s.params["params"]; ok {
			s.params = obj(v)
		}
		s.paramsAt = s.now()
	}
	if d == nil {
		return nil
	}
	var threshold any
	if s.params != nil {
		v := field(s.params, "miner_prune_blocks", "minerPruneBlocks")
		n, ok := number(v)
		if ok || v == nil {
			if n == 0 {
				n = 120960
			}
			threshold = n
		}
	}
	out := object{"age_warning_threshold_blocks": threshold, "oldest_lock_job_id": nil, "lock_warning": nil}
	pockets, _ := number(d["pockets_measured"])
	for i, k := range []string{"held_total", "held_count", "oldest_age_blocks", "bond_escrowed_total", "bond_escrowed_count", "jurors_locked_count", "oldest_lock_age_blocks"} {
		key := []string{"total_udndr", "count", "oldest_age_blocks", "bond_escrowed_udndr", "bond_escrowed_count", "jurors_locked", "oldest_lock_age_blocks"}[i]
		if i >= 3 && pockets < 2 || i >= 5 && pockets < 3 {
			out[key] = nil
			continue
		}
		n, ok := number(d[k])
		if !ok && d[k] != nil {
			return nil
		}
		out[key] = n
	}
	warning := func(k string) bool { return threshold != nil && out[k].(int64) > threshold.(int64) }
	out["age_warning"] = warning("oldest_age_blocks")
	if pockets >= 3 {
		out["oldest_lock_job_id"] = str(d["oldest_lock_job_id"])
		out["lock_warning"] = warning("oldest_lock_age_blocks")
	}
	return out
}
