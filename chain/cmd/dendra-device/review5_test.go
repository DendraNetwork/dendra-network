package main

// Reviewer bench, fifth pass (6241073b): the 24 h expiry is the client's word, not the chain's. A
// transaction without a timeout height stays valid as long as its sequence is free.

import (
	"testing"
	"time"
)

// Run 1: the node answers open-job A "code 5" and keeps it. A day passes. Run 2: A is "expired" and
// abandoned, no pin is returned; the holder sends A just before signAndSend reads the account, so C
// is signed at s+1 and both escrows exist. The node is truthful on every sequence and record.
func TestRevExpiredOpeningIsStillValidAndLandsBesideTheNext(t *testing.T) {
	r := newRig(t, 100, nil)
	clock := time.Now()
	r.d.journal.now = func() time.Time { return clock }
	f := r.f
	f.mu.Lock()
	f.holdBlocks = true
	f.lieAtCheck = func(settle bool) bool { return !settle }
	f.mu.Unlock()
	_, err1 := r.ask(t, fastOptions("q"))
	f.mu.Lock()
	held := f.mempool // the node evicts A; someone keeps it
	f.mempool = nil
	f.holdBlocks, f.lieAtCheck = false, nil
	reads := 0
	f.onAccountRead = func() {
		if reads++; reads == 2 { // signAndSend's read in run 2: A comes back and lands first
			f.mempool = append(f.mempool, held...)
			f.mine()
		}
	}
	f.mu.Unlock()
	clock = clock.Add(25 * time.Hour)
	out2, err2 := r.ask(t, fastOptions("q"))
	t.Logf("run 1: %v\nrun 2: err=%v settled=%v jobs=%d\njournal:\n%s", err1, err2, out2 != nil && out2.Settled, len(f.jobs), r.journalText())
	if len(f.jobs) > 1 {
		t.Fatalf("two escrows: the expired opening was valid all along and landed beside the next one")
	}
}
