package main

import (
	"cmp"
	"context"
	"net/url"
	"slices"
	"strings"
)

// minerRows bounds the list of ?part=miners. The miners present come first.
const minerRows = 2000

// rowsKey carries that list from the reading to the service. It is not part of /proof.
const rowsKey = "miner_rows"

// member is a registered miner, read at the height of the job listing.
type member struct {
	id, operator    string
	models          []string
	since           []uint64 // the height each model was declared at
	stake           uint64
	demand, claimed uint64
	judge, seatRead bool
	seated, missed  uint64
	registered      mark // a height
	proved          mark // a presence window
	committed       mark // a height
	present         bool
	presenceRead    bool
}

// registry lists the registered miners. An incomplete list is not a list.
func (s *service) registry(ctx context.Context, h int64) ([]member, bool) {
	out := []member{}
	size := 0
	read := s.reader.walk(ctx, "miner", h, func(row object) bool {
		m := member{id: str(field(row, "minerId", "miner_id")), operator: str(row["operator"])}
		served, ok := rows(row["served"])
		for _, x := range served {
			at, _ := number(field(obj(x), "sinceHeight", "since_height"))
			m.models, m.since = append(m.models, str(field(obj(x), "modelId", "model_id"))), append(m.since, uint64(max(at, 0)))
			size += len(m.models[len(m.models)-1])
		}
		for name, to := range map[string]*uint64{"stake": &m.stake, "demand": &m.demand, "subsidy_claimed": &m.claimed} {
			if n, read := number(row[name]); read && n >= 0 {
				*to = uint64(n)
			} else if row[name] != nil {
				return false
			}
		}
		size += len(m.id) + len(m.operator)
		out = append(out, m)
		return ok && len(m.id) <= 512 && size <= 8<<20
	})
	return out, read
}

// mark is a number that the chain may keep for a miner. A mark not found is a number that the chain does not hold.
type mark struct {
	value       uint64
	found, read bool
}

func (k mark) put(row object, name string) {
	if k.found {
		row[name] = k.value
	} else if k.read {
		row[name] = nil
	}
}

// examine reads, for each miner, its judge seat and the marks that the work draw checks. A read that fails is tried again,
// twice at most.
func (s *service) examine(ctx context.Context, members []member, params object, h int64) {
	window, known := number(params["avail_epoch_blocks"])
	for range 3 {
		for i := range members {
			m := &members[i]
			if !m.seatRead {
				if d := s.reader.restDoc(ctx, jobsPath+"miner_judge/"+url.PathEscape(m.id), h, 5); d != nil {
					role, valid := d["declared"].(bool)
					since, _ := number(d["declared_height"])
					missed, _ := number(d["missed_draws"])
					m.judge, m.seated, m.missed = role, uint64(max(since, 0)), uint64(max(missed, 0))
					m.seatRead = valid || d["declared"] == nil
				}
			}
			for name, k := range map[string]*mark{"miner_registered_height": &m.registered, "miner_last_present_epoch": &m.proved, "miner_last_commit_height": &m.committed} {
				if !k.read {
					k.value, k.found, k.read = s.reader.stored(ctx, name+"/value/"+m.id, h)
				}
			}
			if known {
				m.present, m.presenceRead = m.presence(uint64(h), uint64(window))
			}
		}
	}
}

// presence follows x/jobs/keeper/presence.go::minerPresentAt: a proof, or the registration, in this window or the one before.
func (m *member) presence(h, window uint64) (present, read bool) {
	if window == 0 {
		return true, true // the chain does not check presence
	}
	epoch := h / window
	if m.proved.found && m.proved.value+1 >= epoch {
		return true, true
	}
	return m.registered.found && m.registered.value/window+1 >= epoch, m.proved.read && m.registered.read
}

// census counts the registered miners and those the chain holds present: all of them when it checks no presence.
func census(members []member, listed bool, params object, h int64) object {
	out := object{"read_at_height": positive(h), "registered": nil, "present": nil, "presence_checked": nil, "unmeasured_reason": nil}
	if window, ok := number(params["avail_epoch_blocks"]); ok {
		out["presence_checked"] = window > 0
	}
	if !listed {
		out["unmeasured_reason"] = "the registered miners could not be listed"
		return out
	}
	out["registered"] = len(members)
	present := 0
	for _, m := range members {
		if !m.presenceRead {
			out["unmeasured_reason"] = "the presence of a miner could not be read"
			return out
		}
		if m.present {
			present++
		}
	}
	out["present"] = present
	return out
}

func judges(members []member, listed bool, params, out object) {
	q, ok := number(params["audit_min_quorum"])
	if !ok {
		return
	}
	if q > 0 {
		out["suspended"] = q == suspended
		if q != suspended {
			out["quorum_required"] = q
		}
	}
	window, ok := number(params["avail_epoch_blocks"])
	if !ok || !listed {
		return
	}
	declared, present := 0, 0
	for _, m := range members {
		if !m.seatRead || m.judge && !m.presenceRead {
			return
		}
		if m.judge {
			declared++
			if m.present {
				present++
			}
		}
	}
	out["judges_declared"] = declared
	if window > 0 {
		out["judges_present"] = present
		if out["quorum_required"] != nil {
			out["below_quorum"] = int64(present) < q
		}
	}
}

// minerList joins the registry and the credits: one row per miner, those present first, then by credit. A miner that
// the registry no longer lists keeps its row while it holds a credit.
func minerList(members []member, credited []*earned) []object {
	type line struct {
		member
		*earned
		listed bool
	}
	lines, at := make([]line, 0, len(members)), map[string]int{}
	for _, m := range members {
		at[m.id] = len(lines)
		lines = append(lines, line{m, &earned{id: m.id}, true})
	}
	var why any
	for _, e := range credited {
		why = e.why
		if i, listed := at[e.id]; listed {
			lines[i].earned = e
		} else {
			lines = append(lines, line{member{id: e.id, seatRead: true, presenceRead: true}, e, false})
		}
	}
	rank := func(l line) int {
		switch {
		case l.present:
			return 0
		case l.listed:
			return 1
		}
		return 2
	}
	slices.SortFunc(lines, func(a, b line) int {
		return cmp.Or(rank(a)-rank(b), b.credited.Cmp(&a.credited), cmp.Compare(b.jobs, a.jobs), strings.Compare(a.member.id, b.member.id))
	})
	out := []object{}
	for _, l := range lines[:min(len(lines), minerRows)] {
		if l.earned.why == nil {
			l.earned.why = why
		}
		row := l.earned.object()
		row["id"], row["registered"], row["models"] = l.member.id, l.listed, append([]string{}, l.models...)
		row["models_since"], row["stake_udndr"] = append([]uint64{}, l.member.since...), l.stake
		l.member.registered.put(row, "registered_height")
		l.proved.put(row, "last_present_epoch")
		l.committed.put(row, "last_commit_height")
		row["demand_udndr"], row["claimed_udndr"] = l.demand, l.claimed
		row["present"], row["judge"], row["judge_since"], row["missed_draws"] = nil, nil, nil, nil
		if l.presenceRead {
			row["present"] = l.present
		}
		if l.seatRead {
			row["judge"], row["judge_since"], row["missed_draws"] = l.judge, l.seated, l.missed
		}
		out = append(out, row)
	}
	return out
}
