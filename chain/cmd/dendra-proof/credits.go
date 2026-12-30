package main

import (
	"math/big"
	"slices"
	"strings"
)

type earned struct {
	id                                    string
	jobs, reversed, unwound, undetermined int64
	credited                              big.Int
	why                                   any // the reason the amounts are not known, nil when they are
}

func (e *earned) count(kind string) {
	switch kind {
	case "reversed":
		e.reversed++
	case "unwound":
		e.unwound++
	case "undetermined":
		e.undetermined++
	default:
		e.jobs++
	}
}

func (e *earned) object() object {
	out := object{"jobs": e.jobs, "reversed": e.reversed, "unwound": e.unwound, "undetermined": e.undetermined,
		"credited_udndr": nil}
	if e.why == nil {
		out["credited_udndr"] = &e.credited
	}
	return out
}

// feeSettings reads the burn, the protocol cut and the hold, in basis points. A field the answer omits is zero.
func feeSettings(params object) (out [3]uint64, ok bool) {
	if params == nil {
		return out, false
	}
	for i, name := range []string{"fee_burn_bps", "protocol_fee_bps", "hold_bps"} {
		n, read := number(params[name])
		if params[name] != nil && !read || n < 0 || n > 10000 {
			return out, false
		}
		out[i] = uint64(n)
	}
	return out, true
}

// share is n*bps/10000 rounded down. It stays inside a uint64 because bps is at most 10000.
func share(n, bps uint64) uint64 { return n/10000*bps + n%10000*bps/10000 }

// ending says how the audit left a job settled on the optimistic path.
func ending(j job) string {
	switch {
	case strings.Contains(j.state, "clawed"):
		return "reversed"
	case strings.Contains(j.state, "unwound"):
		return "unwound"
	case strings.Contains(j.state, "adjudicated"):
		if slices.ContainsFunc(j.slashes, func(x slash) bool { return x.miner == j.miner }) {
			return "reversed"
		}
		return "undetermined"
	}
	return "jobs"
}

// credits sums what each miner was credited on the optimistic path, so that a reader does not download the listing.
// The amounts apply the fee settings of today to every fee. They are null, with the reason, when these settings were
// not read or cannot have been those of a settlement.
func credits(jobs []job, bps [3]uint64, known bool, h int64) (object, []*earned) {
	var why any
	if !known {
		why = "the fee settings could not be read"
	}
	var total earned
	other := 0
	per := map[string]*earned{}
	for _, j := range jobs {
		if !strings.Contains(j.state, "paid") && !strings.Contains(j.state, "settled") {
			continue
		}
		if !strings.Contains(j.state, "+paid+optimistic") || j.miner == "" {
			other++
			continue
		}
		e := per[j.miner]
		if e == nil {
			e = &earned{id: j.miner}
			per[j.miner] = e
		}
		kind := ending(j)
		e.count(kind)
		total.count(kind)
		if kind == "reversed" || kind == "undetermined" {
			continue
		}
		cost := share(j.fee, bps[0]) + share(j.fee, bps[1])
		if bps[0]+bps[1] > 10000 || cost >= j.fee {
			// The chain refuses such a fee, so the settings have changed since this job was settled.
			if why == nil {
				why = "a settled fee does not cover the burn and the protocol cut of today"
			}
			continue
		}
		net := j.fee - cost
		if kind == "unwound" {
			net -= share(net, bps[2]) // the held part went back to the client
		}
		now := new(big.Int).SetUint64(net)
		e.credited.Add(&e.credited, now)
		total.credited.Add(&total.credited, now)
	}
	list := make([]*earned, 0, len(per))
	for _, e := range per {
		e.why = why
		list = append(list, e)
	}
	total.why = why
	out := total.object()
	out["read_at_height"], out["other_paths"], out["amounts_unmeasured_reason"], out["miners"] = positive(h), other, why, len(list)
	return out, list
}
