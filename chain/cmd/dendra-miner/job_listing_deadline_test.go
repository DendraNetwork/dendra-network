package main

import (
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

func TestSharedListingLeavesTimeForTheLastVerdictPhase(t *testing.T) {
	const commitEnd, revealEnd = 120, 180
	const walkTime = 64 * time.Second // one second per page in the audited 64-page listing
	const blockTime = time.Duration(chaintime.TargetBlockSeconds) * time.Second
	const poll = time.Duration(revealPoll * float64(time.Second))
	start := time.Unix(1000, 0)
	now := start
	shared := jobwalk.NewShared()
	shared.Now = func() time.Time { return now }
	walks := 0
	walk := func() ([]wire.Object, error) {
		walks++
		// The phase changes just after the previous walk samples a job on its first page.
		phase := now.After(start)
		now = now.Add(walkTime)
		return []wire.Object{{"new_phase": phase}}, nil
	}
	c := juryClock{sealed: true, final: true, round: 1, commitEnd: commitEnd, revealEnd: revealEnd}
	for now.Sub(start) < (revealEnd-commitEnd)*blockTime {
		pages, err := shared.Pages("node", walk)
		if err != nil {
			t.Fatal(err)
		}
		if pages[0]["new_phase"] == true {
			break
		}
		now = now.Add(poll)
	}
	latest := int64(commitEnd) + int64(now.Sub(start)/blockTime)
	r := sealbox.Record{Confirmed: 1}
	if step, _ := sealedNext(r, c, latest); step != sealedReveal {
		t.Fatalf("the phase was discovered at block %d, too late to reveal before %d", latest, revealEnd)
	}
	if walks != 2 || now.Sub(start) < 2*walkTime+time.Minute {
		t.Fatalf("the cache gave only %s between walks", now.Sub(start)-2*walkTime)
	}
}
