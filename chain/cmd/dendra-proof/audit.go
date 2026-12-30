package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const suspended = 2147483647

func attributes(e object) (map[string]string, bool) {
	list, ok := rows(e["attributes"])
	if !ok {
		return nil, false
	}
	out := map[string]string{}
	for _, a := range list {
		k, kOK := obj(a)["key"].(string)
		v, vOK := obj(a)["value"].(string)
		if _, found := out[k]; found || !kOK || !vOK {
			return nil, false
		}
		out[k] = v
	}
	return out, true
}

type unwinds struct {
	never   set
	unknown int
}
type originCache struct {
	chain         string
	through       int64
	noSeed, drawn set
	bytes         int
}

func unwindCandidates(jobs []job) (set, int) {
	ids := set{}
	count := 0
	for _, j := range jobs {
		if !strings.Contains(j.state, "unwound") {
			continue
		}
		mk := strings.Split(j.state, "+")
		if slices.Contains(mk, "resolved") && slices.Contains(mk, "unwound") {
			count++
			if !slices.Contains(mk, "disputed") {
				ids[j.id] = true
			}
		}
	}
	return ids, count
}

func (s *service) readOrigins(ctx context.Context, jobs []job, listed, tip int64) *unwinds {
	ids, count := unwindCandidates(jobs)
	out := &unwinds{never: set{}}
	if len(ids) == 0 {
		return out
	}
	status := s.reader.rpcDoc(ctx, "/status", nil, true)
	info := obj(status["sync_info"])
	latest, _ := number(info["latest_block_height"])
	if digits(info["earliest_block_height"]) != "1" || listed <= 0 || listed > tip || tip > latest {
		return nil
	}
	network, hash := str(obj(status["node_info"])["network"]), str(info["earliest_block_hash"])
	if !s.acceptsChain(network) || hash == "" {
		return nil
	}
	cache := &s.origins
	chain := network + ":" + hash
	if chain != cache.chain || cache.through > tip || len(cache.noSeed)+len(cache.drawn) > maxRows {
		*cache = originCache{chain: chain, noSeed: set{}, drawn: set{}}
	}
	if s.reader.countBlocks(ctx, "block.height = "+decimal(tip), network, tip, tip) != 1 {
		return nil
	}
	end := " AND block.height <= " + decimal(listed)
	seen := s.reader.countBlocks(ctx, "audit_retention_unwound.job_id EXISTS"+end, network, 1, listed)
	if seen < 1 || seen > int64(count) {
		return nil
	}
	numeric := s.reader.countBlocks(ctx, "audit_retention_unwound.age_blocks >= 0"+end, network, 1, listed)
	if numeric < 0 {
		return nil
	}
	condition := "audit_draw_deferred.unwound EXISTS"
	if numeric == seen {
		condition = "audit_draw_deferred.unwound > 0"
	}
	query := condition + " AND block.height > " + decimal(cache.through) + " AND block.height <= " + decimal(tip)
	if !cache.readUnwinds(ctx, s.reader, query, network, tip) {
		return nil
	}
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		if !cache.noSeed[id] {
			continue
		}
		if strings.IndexFunc(id, func(c rune) bool { return c < 32 || c == 127 || c == 39 || c == 34 || c == 92 }) >= 0 {
			out.unknown++
			continue
		}
		if _, ok := cache.drawn[id]; !ok {
			n := s.reader.countBlocks(ctx, "audit_draw_deferred.job_id='"+id+"' AND block.height <= "+decimal(tip), network, 1, tip)
			if n < 0 {
				return nil
			}
			cache.drawn[id] = n > 0
		}
		if !cache.drawn[id] {
			out.never[id] = true
		}
	}
	return out
}

func (r *reader) countBlocks(ctx context.Context, query, network string, low, high int64) int64 {
	d := r.rpcDoc(ctx, "/block_search", url.Values{"query": {strconv.Quote(query)}, "page": {"1"}, "per_page": {"1"}}, true)
	n, ok := number(d["total_count"])
	blocks, valid := rows(d["blocks"])
	if !ok || !valid || int64(len(blocks)) != min(n, 1) {
		return -1
	}
	if n > 0 {
		height, ok := searchHeight(blocks[0], network)
		if !ok || height < low || height > high {
			return -1
		}
	}
	return n
}

func searchHeight(result any, network string) (int64, bool) {
	header := obj(obj(obj(result)["block"])["header"])
	h, ok := number(header["height"])
	return h, ok && header["chain_id"] == network
}

func (cache *originCache) readUnwinds(ctx context.Context, r *reader, query, network string, tip int64) bool {
	read := int64(0)
	for page := 1; page <= 100; page++ {
		d := r.rpcDoc(ctx, "/block_search", url.Values{"query": {strconv.Quote(query)}, "page": {strconv.Itoa(page)}, "per_page": {"100"}, "order_by": {`"asc"`}}, true)
		total, ok := number(d["total_count"])
		blocks, valid := rows(d["blocks"])
		if !ok || !valid || len(blocks) > 100 || read+int64(len(blocks)) > total {
			return false
		}
		for _, b := range blocks {
			h, ok := searchHeight(b, network)
			if !ok || h <= cache.through || h > tip {
				return false
			}
			block := r.rpcDoc(ctx, "/block_results", heightQuery(h), true)
			got, ok := number(block["height"])
			if !ok || got != h || !cache.recordUnwinds(block) {
				return false
			}
			cache.through = h
			read++
		}
		if read == total {
			cache.through = tip
			return true
		}
		if len(blocks) == 0 {
			return false
		}
	}
	return false
}

func (cache *originCache) recordUnwinds(block object) bool {
	events, _ := rows(block["finalize_block_events"])
	var found bool
	var n int64
	var names []string
	for _, raw := range events {
		e := obj(raw)
		kind := str(e["type"])
		if kind != "audit_draw_deferred" && kind != "audit_retention_unwound" {
			continue
		}
		a, ok := attributes(e)
		if !ok {
			return false
		}
		if kind == "audit_draw_deferred" && a["unwound"] != "" {
			v, ok := number(a["unwound"])
			if !ok || v > maxRows {
				return false
			}
			n += v
			found = true
		} else if kind == "audit_retention_unwound" && a["job_id"] != "" {
			names = append(names, a["job_id"])
		}
	}
	if !found || n > int64(len(names)) {
		return false
	}
	if n == 0 {
		return true
	}
	for _, id := range names {
		if cache.noSeed[id] {
			continue
		}
		if len(cache.noSeed) >= maxRows || len(id) > 4096 || cache.bytes+len(id) > 48<<20 {
			*cache = originCache{}
			return false
		}
		cache.bytes += len(id)
		cache.noSeed[id] = true
	}
	return true
}

func (r *reader) stored(ctx context.Context, k string, h int64) (uint64, bool, bool) {
	d := r.rpcDoc(ctx, "/abci_query", url.Values{"height": {decimal(h)}, "path": {`"/store/jobs/key"`}, "data": {"0x" + hex.EncodeToString([]byte(k))}}, false)
	a := obj(d["response"])
	height, _ := number(a["height"])
	code, ok := number(a["code"])
	if height != h || a["code"] != nil && (!ok || code != 0) || str(a["key"]) != base64.StdEncoding.EncodeToString([]byte(k)) {
		return 0, false, false
	}
	v, err := base64.StdEncoding.DecodeString(str(a["value"]))
	if err != nil || len(v) != 0 && len(v) != 8 {
		return 0, false, false
	}
	if len(v) == 0 {
		return 0, false, true
	}
	return binary.BigEndian.Uint64(v), true, true
}

type model struct{ judge, embed string }
type observation struct{ eligible, floor int64 }
type tally struct {
	counts   counter
	eligible map[model]observation
	unwound  set
}
type window struct {
	chain   string
	through int64
	blocks  map[int64]tally
	bytes   int
}

// Include map overhead in the window bound, even for blocks with a single event.
func (b tally) retained() int {
	n := 512
	for id := range b.unwound {
		n += len(id) + 64
	}
	for m := range b.eligible {
		n += len(m.judge) + len(m.embed) + 96
	}
	return n
}

func (s *service) auditHealth(ctx context.Context, jobs []job, h int64, without set, members []member, listed bool, params object) object {
	d := object{"read_at_height": h, "judges_declared": nil, "judges_present": nil, "quorum_required": nil, "suspended": nil, "below_quorum": nil, "last_24h": nil, "unmeasured_reason": nil}
	judges(members, listed, params, d)
	report, ok := s.readWindow(ctx, jobs, h, without)
	if !ok {
		d["unmeasured_reason"] = "the audit events of the last 24 hours could not be read"
	} else if report == nil {
		d["unmeasured_reason"] = "the blocks of the last 24 hours are not all read yet"
	} else {
		d["last_24h"] = report
	}
	return d
}

func (s *service) readWindow(ctx context.Context, jobs []job, height int64, without set) (object, bool) {
	d := s.reader.rpcDoc(ctx, "/status", nil, true)
	sync := obj(d["sync_info"])
	tip, ok := number(sync["latest_block_height"])
	low, valid := number(sync["earliest_block_height"])
	chain := str(sync["earliest_block_hash"])
	if !ok || !valid || chain == "" || low < 1 {
		return nil, false
	}
	if tip < height || str(obj(d["node_info"])["network"]) != "dendra" {
		return nil, true
	}
	end, ok := s.reader.auditTime(ctx, height)
	if !ok {
		return nil, false
	}
	low, ok = s.reader.windowStart(ctx, low, height, end.Add(-24*time.Hour))
	if !ok || low == 0 {
		return nil, ok
	}
	w := &s.auditWindow
	w.trim(chain, low, height)
	models := map[string]model{}
	pairs := map[model]bool{}
	for _, j := range jobs {
		if j.judge != "" && j.embed != "" {
			m := model{j.judge, j.embed}
			models[j.id] = m
			pairs[m] = true
		}
	}
	if len(pairs) > 4096 {
		return nil, false
	}
	deadline := time.Now().Add(8 * time.Second)
	for w.through < height {
		if time.Now().After(deadline) {
			return nil, true
		}
		h := w.through + 1
		b, ok := tallyBlock(s.reader.rpcDoc(ctx, "/block_results", heightQuery(h), true), h, models)
		if !ok {
			return nil, false
		}
		if len(b.counts)+len(b.eligible)+len(b.unwound) > 0 {
			w.bytes += b.retained()
			if w.bytes > 16<<20 {
				*w = window{}
				return nil, false
			}
			w.blocks[h] = b
		}
		w.through = h
	}
	return w.report(low, end, pairs, without), true
}

func (r *reader) auditTime(ctx context.Context, h int64) (time.Time, bool) {
	b := obj(r.rpcDoc(ctx, "/header", heightQuery(h), true)["header"])
	got, _ := number(b["height"])
	t, err := time.Parse(time.RFC3339Nano, str(b["time"]))
	return t, err == nil && got == h && b["chain_id"] == "dendra"
}

// A zero height with a successful read means the retained history is too short.
func (r *reader) windowStart(ctx context.Context, low, height int64, cutoff time.Time) (int64, bool) {
	if low != 1 {
		t, ok := r.auditTime(ctx, low)
		if !ok {
			return 0, false
		}
		if t.After(cutoff) {
			return 0, true
		}
	}
	for high := height; low < high; {
		mid := low + (high-low)/2
		t, ok := r.auditTime(ctx, mid)
		if !ok {
			return 0, false
		}
		if t.Before(cutoff) {
			low = mid + 1
		} else {
			high = mid
		}
	}
	return low, true
}

func (w *window) trim(chain string, low, height int64) {
	if w.chain != chain || w.through < low-1 || w.through > height {
		*w = window{chain, low - 1, map[int64]tally{}, 0}
	}
	for h, b := range w.blocks {
		if h < low {
			w.bytes -= b.retained()
			delete(w.blocks, h)
		}
	}
}

func (w *window) report(low int64, end time.Time, pairs map[model]bool, without set) object {
	counts := counter{}
	eligible := map[model]observation{}
	seen := set{}
	for _, h := range slices.Sorted(maps.Keys(w.blocks)) {
		b := w.blocks[h]
		for k, v := range b.counts {
			counts[k] += v
		}
		maps.Copy(eligible, b.eligible)
		for id := range b.unwound {
			if without[id] {
				seen[id] = true
			}
		}
	}
	rows := []object{}
	for _, m := range slices.SortedFunc(maps.Keys(pairs), func(a, b model) int {
		if a.judge == b.judge {
			return strings.Compare(a.embed, b.embed)
		}
		return strings.Compare(a.judge, b.judge)
	}) {
		row := object{"judge_model": m.judge, "embedding_model": m.embed, "eligible": nil, "quorum_required": nil}
		if v, ok := eligible[m]; ok {
			row["eligible"] = v.eligible
			if v.floor != suspended {
				row["quorum_required"] = v.floor
			}
		}
		rows = append(rows, row)
	}
	var n any
	if without != nil {
		n = len(seen)
	}
	return object{"from_height": low, "through_height": w.through, "ends_at_epoch": end.Unix(), "unwound_without_jury": n, "eligible_by_model": rows,
		"seats_assigned": counts["seats_assigned"], "seats_committed": counts["seats_committed"], "seats_revealed": counts["seats_revealed"],
		"verdicts": object{"valid": counts["valid"], "invalid": counts["invalid"], "abstained": counts["abstained"]}}
}

func tallyBlock(d object, h int64, models map[string]model) (tally, bool) {
	out := tally{counter{}, map[model]observation{}, set{}}
	got, _ := number(d["height"])
	events, ok := rows(d["finalize_block_events"])
	txs, valid := rows(d["txs_results"])
	_, haveEvents := d["finalize_block_events"]
	_, haveTx := d["txs_results"]
	if got != h || !ok || !valid || !haveEvents || !haveTx {
		return out, false
	}
	for _, raw := range events {
		e := obj(raw)
		kind := str(e["type"])
		key := map[string]string{"audit_requested": "committee", "redo_committee_anchored": "committee", "audit_round_opened": "replacements", "audit_rejudged": "commit_end", "audit_draw_deferred": "eligibles", "audit_retention_unwound": "job_id"}[kind]
		if key == "" {
			continue
		}
		a, ok := attributes(e)
		if !ok {
			return out, false
		}
		if _, exists := a[key]; !exists {
			continue
		}
		switch kind {
		case "audit_retention_unwound":
			if len(a["job_id"]) > 4096 {
				return out, false
			}
			out.unwound[a["job_id"]] = true
		case "audit_draw_deferred":
			if m, found := models[a["job_id"]]; found {
				n, ok := number(a["eligibles"])
				floor, valid := number(a["floor"])
				if !ok || !valid {
					return out, false
				}
				out.eligible[m] = observation{n, floor}
			}
		default:
			if kind == "audit_rejudged" {
				key = "committee"
			}
			ids, ok := a[key]
			if !ok {
				return out, false
			}
			if ids != "" {
				out.counts["seats_assigned"] += 1 + strings.Count(ids, ",")
			}
		}
	}
	for _, raw := range txs {
		tx := obj(raw)
		if tx == nil {
			return out, false
		}
		if code, exists := tx["code"]; exists {
			n, ok := number(code)
			if !ok {
				return out, false
			}
			if n != 0 {
				continue
			}
		}
		events, ok := rows(tx["events"])
		if !ok {
			return out, false
		}
		for _, raw := range events {
			e := obj(raw)
			switch e["type"] {
			case "verdict_sealed", "verdict_revealed":
				a, ok := attributes(e)
				if !ok {
					return out, false
				}
				if e["type"] == "verdict_sealed" {
					out.counts["seats_committed"]++
					continue
				}
				vote := map[string]string{"VERDICT_VOTE_VALID": "valid", "VERDICT_VOTE_INVALID": "invalid", "VERDICT_VOTE_ABSTAIN": "abstained", "VERDICT_VOTE_ABSTAIN_ANSWER": "abstained"}[a["vote"]]
				if vote == "" {
					return out, false
				}
				out.counts["seats_revealed"]++
				out.counts[vote]++
			}
		}
	}
	return out, true
}
