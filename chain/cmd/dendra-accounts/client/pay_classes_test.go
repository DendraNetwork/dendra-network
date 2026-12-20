package main

import (
	"fmt"
	"math"
	"testing"
)

type payClass struct {
	memoryGB, priceOut, floor int64
	// The class's share of the last 2,000 paid workload jobs and the escrow each carried on chain before this rule.
	jobs, observedFee int64
}

// The mainnet text classes as the active registry prices them, then classes the registry may add later: the rule
// must place those by price without a code change.
var payClasses = []payClass{
	{8, 500_000, 500, 966, 3600},
	{12, 1_000_000, 1000, 403, 3600},
	{24, 2_000_000, 2000, 108, 16458},
	{32, 2_000_000, 2000, 423, 3086},
	{48, 3_000_000, 3000, 100, 16200},
	{16, 1_500_000, 1500, 0, 0},
	{64, 4_000_000, 4000, 0, 0},
}

// A larger card never earns less per job, a higher registry price always earns more, and the spend at the current
// class mix stays within 5% of what the chain paid before.
func TestWorkloadPayFollowsCardSize(t *testing.T) {
	c := config{fee: math.MaxInt32, targetPercent: 50, jobsPerMiner: 168}
	fees := map[int64]int64{}
	for _, row := range payClasses {
		m := candidate{Class: fmt.Sprintf("text-%dgb", row.memoryGB), Kind: "text", Floor: row.floor,
			priceIn: row.priceOut / 4, priceOut: row.priceOut}
		fee, ok := c.escrow(m, 100, 256)
		if !ok {
			t.Fatalf("%s: no escrow", m.Class)
		}
		fees[row.memoryGB] = fee
	}
	for _, a := range payClasses {
		for _, b := range payClasses {
			if a.memoryGB >= b.memoryGB {
				continue
			}
			if fees[b.memoryGB] < fees[a.memoryGB] {
				t.Errorf("text-%dgb pays %d per job, less than text-%dgb at %d", b.memoryGB, fees[b.memoryGB], a.memoryGB, fees[a.memoryGB])
			}
			if b.priceOut > a.priceOut && fees[b.memoryGB] <= fees[a.memoryGB] {
				t.Errorf("text-%dgb is priced above text-%dgb but pays %d, not more than %d", b.memoryGB, a.memoryGB, fees[b.memoryGB], fees[a.memoryGB])
			}
		}
	}
	var before, after int64
	for _, row := range payClasses {
		before += row.jobs * row.observedFee
		after += row.jobs * fees[row.memoryGB]
	}
	if ratio := float64(after) / float64(before); ratio < 0.95 || ratio > 1.05 {
		t.Errorf("spend at the current mix moves from %d to %d udndr (x%.3f), beyond 5%%", before, after, ratio)
	}
	t.Logf("fee per job by card size in GB: %v; spend per 2,000 jobs %d -> %d udndr", fees, before, after)
}
