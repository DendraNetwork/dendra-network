package main

import (
	"strconv"
	"testing"
	"time"
)

func TestScheduleBounds(t *testing.T) {
	seed := []byte("0123456789abcdef0123456789abcdef")
	for i := 0; i < 200; i++ {
		o := spread(seed, strconv.Itoa(i), windowNormal)
		if o < 0 || o >= windowNormal {
			t.Fatalf("offset %v outside the window", o)
		}
	}
	// Spread over the window: of 200 releases, offsets fall in every quarter.
	var q [4]int
	for i := 0; i < 200; i++ {
		q[int(spread(seed, strconv.Itoa(i), windowNormal)/(windowNormal/4))]++
	}
	for i, n := range q {
		if n < 20 {
			t.Errorf("quarter %d holds %d of 200 offsets", i, n)
		}
	}
	base := mustTime(t, "2026-11-08T00:00:00Z")
	s := seenRelease{FirstSeen: base, FirstHeight: 1000}
	// Normal: not before 6 h, by the clock.
	if ready(s, false, 0, base.Add(delayNormal-1), 1000+delayNormalBlocks).Ready {
		t.Error("normal release ready before its delay")
	}
	if !ready(s, false, 0, base.Add(delayNormal), 1000+delayNormalBlocks).Ready {
		t.Error("normal release not ready at its delay")
	}
	// The blocks hold it too: the clock alone is not enough while the chain has not moved.
	if r := ready(s, false, 0, base.Add(10*delayNormal), 1000+delayNormalBlocks-1); r.Ready || r.BlocksLeft != 1 {
		t.Errorf("normal release ready with one block missing: %+v", r)
	}
	// Nor the blocks alone: a liar that answers a high height does not shorten the clock.
	if ready(s, false, 0, base.Add(time.Minute), 1<<40).Ready {
		t.Error("a high height shortened the delay")
	}
	// The chain unread: the clock decides.
	if !ready(seenRelease{FirstSeen: base, FirstHeight: -1}, false, 0, base.Add(delayNormal), -1).Ready {
		t.Error("an unread chain held a release past its clock")
	}
	// The offset is added.
	if ready(s, false, time.Hour, base.Add(delayNormal), 1000+delayNormalBlocks).Ready {
		t.Error("the offset is not added")
	}
	// Urgent: no delay, no block count.
	if !ready(s, true, 0, base, 1000).Ready {
		t.Error("an urgent release waits")
	}
	// observe: a first height is taken once, and a height that goes down starts the count again.
	o := seenRelease{FirstSeen: base, FirstHeight: -1}
	o.observe(-1)
	o.observe(500)
	o.observe(900)
	if o.FirstHeight != 500 {
		t.Errorf("first height %d, want 500", o.FirstHeight)
	}
	o.observe(100)
	if o.FirstHeight != 100 {
		t.Errorf("a lower height did not restart the count: %d", o.FirstHeight)
	}
	if window(true) != windowUrgent || window(false) != windowNormal {
		t.Error("windows")
	}
	if delayNormalBlocks != 4320 {
		t.Errorf("delayNormalBlocks %d", delayNormalBlocks)
	}
}
