package main

// Reviewer benches, sixth pass (82b9cd06): an expiry written in the journal outlives the one run its pin
// protects.

// (One change from the reviewer's file: the final assertion, see the comments below.)

import (
	"strings"
	"testing"
)

// openA leaves open-job A unresolved in the journal (its answer lost), and returns A, kept by a holder.
func openA(t *testing.T, r *rig) []pendingTx {
	f := r.f
	f.mu.Lock()
	f.holdBlocks, f.dropReply = true, true
	f.mu.Unlock()
	_, err := r.ask(t, fastOptions("q"))
	f.mu.Lock()
	held := f.mempool
	f.mempool = nil
	f.holdBlocks = false
	f.mu.Unlock()
	if len(held) != 1 {
		t.Fatalf("run 1: %v, %d in the mempool", err, len(held))
	}
	t.Logf("run 1: %v (A limit %d, chain height %d)", err, held[0].limit, f.height)
	return held
}

// Honest node, no lie at all. Run 2 reads the account (sequence s free) and only then the height.
// Between the two reads A lands in block L (its own limit, allowed) and one more block comes: the
// height then reads L+1, past the limit, and A is written "open-abandoned" on a stale sequence.
// The pin stops run 2; run 3 has nothing pending and signs at s+1.
func TestRevExpiryReadsTheAccountBeforeTheHeight(t *testing.T) {
	r := newRig(t, 100, nil)
	f := r.f
	held := openA(t, r)
	L := int(held[0].limit)
	f.mu.Lock()
	f.height = L - 1
	reads, armed := 0, false
	f.onAccountRead = func() { reads++; armed = reads == 2 } // resolveEarlier's read
	f.onRequest = func() {
		p := f.restPaths[len(f.restPaths)-1]
		if armed && strings.HasSuffix(p, "/blocks/latest") {
			armed = false
			f.mempool = append(f.mempool, held...)
			f.mine() // block L: A is included
			f.mine() // block L+1, empty
		}
	}
	f.mu.Unlock()
	_, err2 := r.ask(t, fastOptions("q"))
	f.mu.Lock()
	f.onAccountRead, f.onRequest = nil, nil
	f.mu.Unlock()
	_, err3 := r.ask(t, fastOptions("q"))
	t.Logf("run 2: %v\nrun 3: %v\njobs=%d violations=%v\njournal:\n%s", err2, err3, len(f.jobs), f.openViolations(), r.journalText())
	// Changed from the reviewer's `len(f.jobs) > 1`: run 3 reads A as opened (a proof) and then opens a
	// new question, so two jobs exist and are right. What must never happen is a second escrow while
	// the client has not read the first as included: the network's own judgement.
	f.mu.Lock()
	bad := f.openViolations()
	f.mu.Unlock()
	if len(bad) > 0 {
		t.Fatalf("two escrows the client had not read the first of as included: %v", bad)
	}
}

// A node that steadily reports the chain far ahead: A is closed as expired while the chain still
// accepts it. The pin protects run 2 (A lands at signAndSend's read, the pin stops it), but the entry
// is closed for good: run 3 signs at s+1.
func TestRevForwardHeightLieClosesForGood(t *testing.T) {
	r := newRig(t, 100, nil)
	f := r.f
	held := openA(t, r)
	f.mu.Lock()
	f.heightFn = func() int { return f.height + 100000 }
	reads := 0
	f.onAccountRead = func() {
		if reads++; reads == 3 { // signAndSend's read in run 2
			f.mempool = append(f.mempool, held...)
			f.mine()
		}
	}
	f.mu.Unlock()
	_, err2 := r.ask(t, fastOptions("q"))
	f.mu.Lock()
	f.onAccountRead = nil
	f.mu.Unlock()
	_, err3 := r.ask(t, fastOptions("q"))
	t.Logf("run 2: %v\nrun 3: %v\njobs=%d violations=%v\njournal:\n%s", err2, err3, len(f.jobs), f.openViolations(), r.journalText())
	// Changed from the reviewer's `len(f.jobs) > 1`: run 3 reads A as opened (a proof) and then opens a
	// new question, so two jobs exist and are right. What must never happen is a second escrow while
	// the client has not read the first as included: the network's own judgement.
	f.mu.Lock()
	bad := f.openViolations()
	f.mu.Unlock()
	if len(bad) > 0 {
		t.Fatalf("two escrows the client had not read the first of as included: %v", bad)
	}
}
