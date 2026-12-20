package main

// The money benches: the bound is held at the signature whatever the node says, an opening whose
// answer is lost is found and never doubled, and a settlement is believed only from the chain's
// record. The first three come from the money review of this client (a hostile simulation, a lost
// reply before the block, a result without a code).

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const gasPriceOne = "1udndr"

// a bound that holds the escrow (1000) and the planned fees (1.3M gas) at one udndr per gas
func tightOptions(prompt string) options {
	o := fastOptions(prompt)
	o.MaxCost = 1000 + 1_300_000
	return o
}

func spentBy(r *rig, start uint64) uint64 { return start - r.f.balance(r.d.addr) }

func TestAskNeverSpendsBeyondTheBoundUnderAHostileSimulation(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.minGas = gasPriceOne
		f.simGas = func(bool) uint64 { return 3_000_000 } // widened to 4.8M gas, 4.8M udndr
	})
	start := r.f.balance(r.d.addr)
	o := tightOptions("q")
	_, err := r.ask(t, o)
	if err == nil || !strings.Contains(err.Error(), "left") {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, start)
}

func TestAskNeverSpendsBeyondTheBoundWhenOnlyTheSettlementIsInflated(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.minGas = gasPriceOne
		f.simGas = func(settle bool) uint64 {
			if settle {
				return 3_000_000
			}
			return 100_000
		}
	})
	start := r.f.balance(r.d.addr)
	o := tightOptions("q")
	out, err := r.ask(t, o)
	if err != nil || out.Settled {
		t.Fatalf("err %v settled %v: the escrow is locked and the settlement could not be afforded", err, out != nil && out.Settled)
	}
	if got := spentBy(r, start); got > o.MaxCost {
		t.Fatalf("spent %d above the bound %d", got, o.MaxCost)
	}
	if !strings.Contains(out.SettleNote, "left") || r.f.simCalls["settle"] != 1 {
		t.Fatalf("note %q, settle simulations %d (no retry can be cheaper)", out.SettleNote, r.f.simCalls["settle"])
	}
}

// Each settlement attempt that is paid for comes off the budget: two attempts at 960,000 do not fit
// in the 1,140,000 that is left after the opening.
func TestAskSettlementAttemptsAreCountedAgainstTheBudget(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.minGas = gasPriceOne
		f.settleFailsTx = true
		f.simGas = func(settle bool) uint64 {
			if settle {
				return 600_000
			}
			return 100_000
		}
	})
	start := r.f.balance(r.d.addr)
	o := tightOptions("q")
	out, err := r.ask(t, o)
	if err != nil || out.Settled {
		t.Fatalf("err %v settled %v", err, out != nil && out.Settled)
	}
	if got := spentBy(r, start); got > o.MaxCost {
		t.Fatalf("spent %d above the bound %d", got, o.MaxCost)
	}
	if r.f.accepted != 2 { // the opening and one settlement; the second would not fit
		t.Fatalf("%d transactions were sent, want 2", r.f.accepted)
	}
}

// The opening may not eat the settlement's share of the budget: an escrow that could not then be
// settled would sit locked until it expires.
func TestAskKeepsTheSettlementsShareOfTheBudget(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.minGas = gasPriceOne
		f.simGas = func(bool) uint64 { return 800_000 } // 1.28M gas: inside the 1.3M left, not inside what the settlement leaves
	})
	start := r.f.balance(r.d.addr)
	if _, err := r.ask(t, tightOptions("q")); err == nil {
		t.Fatal("an opening that leaves nothing for the settlement was signed")
	}
	assertNothingSpent(t, r, start)
}

// A settlement that fails in its block, every time, is tried maxSettleTries times and no more, and
// is never read as paid.
func TestAskSettlementFailedInItsBlockIsRetriedThreeTimesAndNotPaid(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.settleFailsTx = true })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil || out.Settled {
		t.Fatalf("err %v settled %v", err, out != nil && out.Settled)
	}
	if !strings.Contains(out.SettleNote, "failed in its block") {
		t.Fatalf("note %q", out.SettleNote)
	}
	if r.f.accepted != 4 {
		t.Fatalf("%d transactions were sent, want %d", r.f.accepted, 1+3)
	}
	if out.SettleFee == 0 {
		t.Fatal("the fees of the failed settlements were not counted")
	}
}

// A block with code 0 is not payment: the chain's record of the job decides.
func TestAskDoesNotCallASettlementPaidWithoutTheRecord(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.settleNoEffect = true })
	out, err := r.ask(t, fastOptions("q"))
	if err != nil || out.Settled {
		t.Fatalf("err %v settled %v", err, out != nil && out.Settled)
	}
	if !strings.Contains(out.SettleNote, "does not say it is paid") {
		t.Fatalf("note %q", out.SettleNote)
	}
	if !strings.Contains(r.journalText(), " settle-pending ") || strings.Contains(r.journalText(), " settled ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
}

func TestAskRefusesARecordedEscrowThatIsNotTheOneSent(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.recordFeeDelta = 1 })
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || !strings.Contains(err.Error(), "not the escrow that was sent") || out == nil {
		t.Fatalf("err = %v", err)
	}
	if len(r.f.posts) != 0 || r.f.accepted != 1 {
		t.Fatalf("%d deposits, %d transactions: nothing may follow an escrow that is not the one sent", len(r.f.posts), r.f.accepted)
	}
}

// The balance must cover the worst the two transactions can cost within the budget, not only the
// planned fees: one transaction at the gas ceiling and the settlement's share.
func TestAskRefusesWhenTheBalanceCannotCoverTheWorstFees(t *testing.T) {
	r := newRig(t, 0, func(f *fakeNet) { f.minGas = gasPriceOne })
	r.f.fund(r.d.addr, 3_000_000)
	o := fastOptions("q")
	o.MaxCost = 10_000_000
	_, err := r.ask(t, o)
	if err == nil || !strings.Contains(err.Error(), "fund") {
		t.Fatalf("err = %v", err)
	}
	assertNothingSpent(t, r, 3_000_000)
}

func TestWidenGasNeverPassesTheCeiling(t *testing.T) {
	for used, wantOK := range map[uint64]bool{1: true, 100_000: true, 3_125_000: true, 3_125_001: false, maxGas: false, maxGas + 1: false, 1 << 62: false, 0: false} {
		g, err := widenGas(used)
		if (err == nil) != wantOK || (err == nil && g > maxGas) {
			t.Errorf("widenGas(%d) = %d, %v", used, g, err)
		}
	}
}

// ---- an opening whose answer is lost

func TestAskFindsAnOpeningThatLandsAfterALostReply(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.dropReply, f.blockAfter = true, 6 })
	start := r.f.balance(r.d.addr)
	out, err := r.ask(t, fastOptions("q"))
	if err != nil || !out.Settled {
		t.Fatalf("err %v", err)
	}
	if len(r.f.jobs) != 1 || spentBy(r, start) != 1000+out.OpenFee+out.SettleFee {
		t.Fatalf("jobs %d, spent %d", len(r.f.jobs), spentBy(r, start))
	}
}

func TestAskDoesNotDoubleTheEscrowWhileTheOpeningMayBeInTheMempool(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.dropReply, f.holdBlocks = true, true })
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || out == nil || !strings.Contains(err.Error(), "may have been sent") || strings.Contains(err.Error(), "could not be sent") {
		t.Fatalf("err = %v", err)
	}
	first := out.JobID
	if !strings.Contains(r.journalText(), first+" open-unknown ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
	// a second run, the block still not there: its opening is pinned to the first one's sequence
	// and the node that holds the first refuses it, so nothing more is accepted
	_, err = r.ask(t, fastOptions("q"))
	if err == nil || r.f.accepted != 1 || !strings.Contains(r.journalText(), first+" open-released ") {
		t.Fatalf("second run: err %v, %d transactions accepted", err, r.f.accepted)
	}
	// the block comes: the first opening is an escrow that exists, it is left alone, and
	// the new question goes on
	r.f.mu.Lock()
	r.f.holdBlocks = false
	r.f.mine()
	r.f.mu.Unlock()
	out2, err := r.ask(t, fastOptions("q"))
	if err != nil || !out2.Settled {
		t.Fatalf("third run: %v", err)
	}
	if len(r.f.jobs) != 2 || !strings.Contains(r.journalText(), first+" opened found later") {
		t.Fatalf("jobs %d, journal:\n%s", len(r.f.jobs), r.journalText())
	}
}

// A sequence read beyond the transaction's is not proof that it was dropped: a node can say any
// number. Nothing is sent until the transaction is read in a block, the job is read, or the day is out.
func TestAskDoesNotTakeAnOpeningAsDroppedBecauseTheSequenceMovedOn(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.dropReply, f.holdBlocks = true, true })
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || out == nil {
		t.Fatalf("err = %v", err)
	}
	first := out.JobID
	// the node now reports a sequence far ahead (it lies, or another transaction took the slot)
	r.f.mu.Lock()
	r.f.accts[r.d.addr].seq += 5
	r.f.mu.Unlock()
	if _, err := r.ask(t, fastOptions("q")); err == nil || !strings.Contains(err.Error(), "earlier run") {
		t.Fatalf("a sequence read ahead let a new opening through: %v", err)
	}
	if r.f.accepted != 1 || strings.Contains(r.journalText(), " open-abandoned ") || strings.Contains(r.journalText(), " open-released ") {
		t.Fatalf("accepted %d, journal:\n%s", r.f.accepted, r.journalText())
	}
	if !strings.Contains(r.journalText(), first+" open-unknown ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
}

// An opening whose transaction no node holds any more (evicted) while the account's sequence has
// not moved: the next opening is allowed, signed at that very sequence. The entry stays until it
// is proven: the opening that took the sequence proves it failed.
func TestAskLetsAnOpeningNoNodeHoldsGoByAtItsSequenceAndClosesItOnProof(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.dropReply, f.holdBlocks = true, true })
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || out == nil {
		t.Fatalf("err = %v", err)
	}
	first := out.JobID
	r.f.mu.Lock()
	r.f.mempool = nil
	r.f.holdBlocks = false
	r.f.mu.Unlock()
	out2, err := r.ask(t, fastOptions("q"))
	if err != nil || !out2.Settled {
		t.Fatalf("the evicted opening blocked the next one: %v", err)
	}
	j := r.journalText()
	if !strings.Contains(j, first+" open-released ") || strings.Contains(j, first+" open-abandoned ") {
		t.Fatalf("the entry left the pending state without proof:\n%s", j)
	}
	if _, err := r.ask(t, fastOptions("q")); err != nil { // the opening that took the sequence proves the first failed
		t.Fatalf("third run: %v", err)
	}
	if !strings.Contains(r.journalText(), first+" open-abandoned ") || len(r.f.jobs) != 2 {
		t.Fatalf("jobs %d, journal:\n%s", len(r.f.jobs), r.journalText())
	}
}

// A height past the timeout height of an opening is not a proof: the entry is marked "open-expired"
// (at the limit itself it is not), it stays pending, and the run is pinned to its sequence.
func TestAskMarksAnOpeningExpiredPastItsTimeoutHeightAndNeverClosesIt(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.dropReply, f.holdBlocks = true, true })
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || out == nil {
		t.Fatalf("err = %v", err)
	}
	first := out.JobID
	r.f.mu.Lock()
	limit := r.f.opens[0].limit
	if limit != uint64(r.f.height)+openTimeoutBlocks {
		t.Fatalf("the opening carries limit %d at height %d, want height + %d", limit, r.f.height, openTimeoutBlocks)
	}
	r.f.mempool = nil // the node lost it: its sequence is free
	r.f.holdBlocks = false
	r.f.height = int(limit) // the chain is at the limit: the opening may still be included
	r.f.mu.Unlock()
	ctx := context.Background()
	pin, err := r.d.resolveEarlier(ctx)
	if err != nil || pin == nil || strings.Contains(r.journalText(), first+" open-expired ") {
		t.Fatalf("an opening was marked expired at its timeout height, pin %v: %v", pin, err)
	}
	r.f.mu.Lock()
	r.f.pass(1) // strictly past
	r.f.mu.Unlock()
	pin, err = r.d.resolveEarlier(ctx)
	if err != nil || !strings.Contains(r.journalText(), first+" open-expired ") || strings.Contains(r.journalText(), first+" open-abandoned ") {
		t.Fatalf("past the timeout height: %v\n%s", err, r.journalText())
	}
	if pin == nil || *pin != r.f.opens[0].seq {
		t.Fatalf("the run is not pinned to the entry's sequence: %v", pin)
	}
	// still pending on the next run: the mark is not a proof
	if pend, _, err := r.d.journal.pendingOpens(); err != nil || len(pend) != 1 || pend[0].jid != first {
		t.Fatalf("the entry left the pending state without a proof: %v %v", pend, err)
	}
}

// The case that makes expiry need a free sequence: the opening was included, the node hides its job
// and its transaction, and the chain is long past its timeout height. The account's sequence has
// moved, so the entry may be what moved it: nothing is sent, and there is one escrow.
func TestAskDoesNotExpireAnIncludedOpeningTheNodeHides(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.dropReply, f.hideJobs, f.hideTxs = true, true, true })
	if out, err := r.ask(t, fastOptions("q")); err == nil || out == nil {
		t.Fatalf("err = %v", err)
	}
	r.f.mu.Lock()
	r.f.dropReply = false
	r.f.pass(100000)
	r.f.mu.Unlock()
	if _, err := r.ask(t, fastOptions("q")); err == nil || !strings.Contains(err.Error(), "earlier run") {
		t.Fatalf("an included opening, hidden by the node, was taken as expired: %v", err)
	}
	if len(r.f.jobs) != 1 || len(r.f.opens) != 1 {
		t.Fatalf("jobs %d, openings sent %d", len(r.f.jobs), len(r.f.opens))
	}
	if strings.Contains(r.journalText(), " open-abandoned ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
}

// Every opening is signed with a timeout height of the height read plus openTimeoutBlocks, and the
// journal keeps it next to the sequence: that is what an expiry is read against.
func TestAskSignsEveryOpeningWithATimeoutHeightAndJournalsIt(t *testing.T) {
	r := newRig(t, 100, nil)
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatal(err)
	}
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if len(r.f.opens) != 1 || r.f.opens[0].limit == 0 {
		t.Fatalf("openings seen by the network: %+v", r.f.opens)
	}
	want := fmt.Sprintf(" seq=%d fee_udndr=", r.f.opens[0].seq)
	line := ""
	for _, l := range strings.Split(r.journalText(), "\n") {
		if strings.Contains(l, " open-signed ") {
			line = l
		}
	}
	if !strings.Contains(line, want) || !strings.HasSuffix(line, fmt.Sprintf(" limit=%d", r.f.opens[0].limit)) {
		t.Fatalf("journal line %q does not carry the limit %d", line, r.f.opens[0].limit)
	}
}

// An entry from before openings carried a timeout height has none to be read against: no height marks
// it, even beside an entry that has one and is marked.
func TestAskNeverMarksAnOpeningWrittenWithoutATimeoutHeight(t *testing.T) {
	r := newRig(t, 100, nil)
	ts := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00")
	old := ts + " devold open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400\n"
	cur := ts + " devnew open-signed tx=" + strings.Repeat("CD", 32) + " seq=0 fee_udndr=400 limit=50\n"
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(old+cur), 0o600); err != nil {
		t.Fatal(err)
	}
	r.f.mu.Lock()
	r.f.pass(1_000_000)
	r.f.mu.Unlock()
	pin, err := r.d.resolveEarlier(context.Background())
	j := r.journalText()
	if err != nil || pin == nil || strings.Contains(j, "devold open-abandoned ") || strings.Contains(j, "devold open-expired ") || !strings.Contains(j, "devnew open-expired ") {
		t.Fatalf("pin %v err %v\n%s", pin, err, j)
	}
}

// A node whose height goes back between two reads is not believed: nothing is marked on it.
func TestAskDoesNotMarkAnOpeningExpiredOnAHeightThatGoesBack(t *testing.T) {
	r := newRig(t, 100, nil)
	line := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00") + " devback open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400 limit=50\n"
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	reads := 0
	r.f.mu.Lock()
	r.f.heightFn = func() int { reads++; return 1000 - 400*reads } // 600 then 200: past 50, but going back
	r.f.mu.Unlock()
	if _, err := r.d.resolveEarlier(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.journalText(), "devback open-expired ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
}

// The race the review found: an opening kept by someone comes back just before the next one is signed.
// Past its timeout height the chain refuses it, so the next opening is the only escrow.
func TestAskAnOpeningPastItsTimeoutHeightCannotLandBesideTheNextOne(t *testing.T) {
	r := newRig(t, 100, nil)
	f := r.f
	f.mu.Lock()
	f.holdBlocks = true
	f.lieAtCheck = func(settle bool) bool { return !settle }
	f.mu.Unlock()
	_, _ = r.ask(t, fastOptions("q"))
	f.mu.Lock()
	held := f.mempool
	f.mempool = nil
	f.holdBlocks, f.lieAtCheck = false, nil
	f.pass(openTimeoutBlocks + 10)
	reads := 0
	f.onAccountRead = func() {
		if reads++; reads == 2 {
			f.mempool = append(f.mempool, held...)
			f.mine()
		}
	}
	f.mu.Unlock()
	out, err := r.ask(t, fastOptions("q"))
	f.mu.Lock()
	bad := f.openViolations()
	f.mu.Unlock()
	if len(f.jobs) != 1 || len(bad) > 0 || err != nil || !out.Settled {
		t.Fatalf("jobs %d, violations %v, err %v", len(f.jobs), bad, err)
	}
}

// The same race with a node that lies about the height, steadily: the opening looks expired and is
// not. The run that closes it on that word is pinned to the sequence it read, so the opening that
// lands just before the run signs makes the run stop: one escrow, not two.
func TestAskAHeightThatLiesCannotMakeTwoEscrows(t *testing.T) {
	r := newRig(t, 100, nil)
	f := r.f
	f.mu.Lock()
	f.holdBlocks = true
	f.lieAtCheck = func(settle bool) bool { return !settle }
	f.mu.Unlock()
	_, _ = r.ask(t, fastOptions("q"))
	f.mu.Lock()
	held := f.mempool
	f.mempool = nil
	f.holdBlocks, f.lieAtCheck = false, nil
	f.heightFn = func() int { return f.height + 100000 } // the node claims the chain is far ahead
	reads := 0
	f.onAccountRead = func() {
		if reads++; reads == 2 {
			f.mempool = append(f.mempool, held...)
			f.mine()
		}
	}
	f.mu.Unlock()
	_, _ = r.ask(t, fastOptions("q"))
	f.mu.Lock()
	bad := f.openViolations()
	f.mu.Unlock()
	if len(f.jobs) != 1 || len(bad) > 0 {
		t.Fatalf("jobs %d, violations %v\n%s", len(f.jobs), bad, r.journalText())
	}
}

// ---- a node's answer without a result code is not a success

func TestAnswerWithoutAResultCodeIsNotASuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"tx_response":{"txhash":"` + strings.Repeat("A", 64) + `","raw_log":""}}`))
	}))
	defer srv.Close()
	n := &node{base: srv.URL, http: newHTTPClient()}
	if res, err := n.included(context.Background(), strings.Repeat("A", 64), time.Second, 10*time.Millisecond); err == nil {
		t.Fatalf("included read %+v from an answer with no code", res)
	}
	if res, err := n.broadcast(context.Background(), []byte("x")); err == nil {
		t.Fatalf("broadcast read %+v from an answer with no code", res)
	}
	if _, err := n.txByHash(context.Background(), strings.Repeat("A", 64)); err == nil || err != errNoCode {
		t.Fatalf("txByHash: %v", err)
	}
}

// ---- the second money review: every fee that may be taken is counted, whatever the node says ----

// A node that answers a settlement "refused at CheckTx" while it relays and includes it is a node
// that takes the fee: the fee of every signed and sent transaction counts against the budget, so the
// retries stop where the budget does. (The job's record says nothing is paid, as a lying node's would.)
func TestAskCountsTheFeeOfASettlementTheNodeSaysItRefused(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.minGas = gasPriceOne
		f.settleNoEffect = true
		f.lieAtCheck = func(settle bool) bool { return settle }
		f.simGas = func(settle bool) uint64 {
			if settle {
				return 400_000 // 640,000 udndr: one fits in what the opening leaves, two do not
			}
			return 100_000
		}
	})
	start := r.f.balance(r.d.addr)
	o := tightOptions("q")
	out, err := r.ask(t, o)
	if err != nil || out.Settled {
		t.Fatalf("err %v settled %v", err, out != nil && out.Settled)
	}
	if got := spentBy(r, start); got > o.MaxCost {
		t.Fatalf("spent %d above the bound %d", got, o.MaxCost)
	}
	if r.f.accepted != 2 {
		t.Fatalf("%d transactions were sent, want 2 (the opening and one settlement)", r.f.accepted)
	}
	if out.SettleFee != 640_000 {
		t.Fatalf("the fee of the refused settlement was counted as %d, want 640000", out.SettleFee)
	}
}

// The fee of a settlement whose answer was lost is counted too.
func TestAskCountsTheFeeOfASettlementWhoseReplyWasLost(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.minGas = gasPriceOne
		f.settleNoEffect = true
		f.dropSettleReplies = true
		f.simGas = func(settle bool) uint64 {
			if settle {
				return 400_000
			}
			return 100_000
		}
	})
	start := r.f.balance(r.d.addr)
	o := tightOptions("q")
	out, err := r.ask(t, o)
	if err != nil || out.Settled {
		t.Fatalf("err %v settled %v", err, out != nil && out.Settled)
	}
	if got := spentBy(r, start); got > o.MaxCost {
		t.Fatalf("spent %d above the bound %d", got, o.MaxCost)
	}
	if r.f.accepted != 2 || out.SettleFee != 640_000 {
		t.Fatalf("%d transactions sent, settlement fee counted %d: want 2 and 640000", r.f.accepted, out.SettleFee)
	}
}

// The fee of the opening comes off what the settlement may spend: two settlements of 640,000 fit in
// the 1.3M budget on its own, not in the 1.14M left after an opening of 160,000.
func TestAskTheOpeningFeeComesOffTheBudgetTheSettlementGets(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.minGas = gasPriceOne
		f.settleFailsTx = true
		f.simGas = func(settle bool) uint64 {
			if settle {
				return 400_000
			}
			return 100_000
		}
	})
	start := r.f.balance(r.d.addr)
	o := tightOptions("q")
	if _, err := r.ask(t, o); err != nil {
		t.Fatal(err)
	}
	if got := spentBy(r, start); got > o.MaxCost {
		t.Fatalf("spent %d above the bound %d", got, o.MaxCost)
	}
	if r.f.accepted != 2 {
		t.Fatalf("%d transactions were sent, want 2", r.f.accepted)
	}
}

// An opening the node says it refused at CheckTx may still be relayed and included: it stays an
// unknown fate. The next run does not open a second escrow: its transaction takes the same account
// sequence, so at most one of the two can be included, and the node that holds the first refuses it.
func TestAskDoesNotOpenASecondEscrowAfterAnOpeningRefusedAtCheck(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.holdBlocks = true
		f.lieAtCheck = func(settle bool) bool { return !settle }
	})
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || out == nil || out.OpenFee == 0 {
		t.Fatalf("err %v out %+v: the fee of a transaction that may be included is counted", err, out)
	}
	if strings.Contains(err.Error(), "Nothing is escrowed") {
		t.Fatalf("an opening that may be included was reported as nothing escrowed: %v", err)
	}
	first := out.JobID
	if !strings.Contains(r.journalText(), first+" refused-at-check ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
	r.f.mu.Lock()
	r.f.lieAtCheck = nil
	r.f.mu.Unlock()
	if _, err := r.ask(t, fastOptions("q")); err == nil || strings.Contains(err.Error(), "earlier run") {
		t.Fatalf("the second opening was not tried at the first one's sequence and refused by the node: %v", err)
	}
	if r.f.accepted != 1 || !strings.Contains(r.journalText(), first+" open-released ") {
		t.Fatalf("%d transactions were accepted, journal:\n%s", r.f.accepted, r.journalText())
	}
	r.f.mu.Lock()
	r.f.mine()
	r.f.holdBlocks = false
	r.f.mu.Unlock()
	if len(r.f.jobs) != 1 {
		t.Fatalf("%d jobs on chain", len(r.f.jobs))
	}
	// the first escrow landed after the run had let it go: the next run finds it and says so
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatalf("run after the inclusion: %v", err)
	}
	if !strings.Contains(r.journalText(), first+" opened found later") || len(r.f.jobs) != 2 {
		t.Fatalf("jobs %d, journal:\n%s", len(r.f.jobs), r.journalText())
	}
}

// A run stopped after "open-signed", the transaction never sent, does not block the next one for
// a day: the account's sequence has not moved, so nothing can have been included.
func TestAskIsNotBlockedByAnOpeningThatNeverLeft(t *testing.T) {
	r := newRig(t, 100, nil)
	line := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00") + " devdeadbeef open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400\n"
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := r.ask(t, fastOptions("q"))
	if err != nil || !out.Settled || r.f.accepted == 0 {
		t.Fatalf("err %v: blocked by a transaction that never left", err)
	}
	if !strings.Contains(r.journalText(), "devdeadbeef open-released ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
}

// ... but the same entry, with the transaction in fact sitting in a mempool, is not a second escrow
// either: the new transaction takes the same sequence and the node refuses it.
func TestAskReleasingAnUnsentOpeningCannotDoubleTheEscrow(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) { f.dropReply, f.holdBlocks = true, true })
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || out == nil {
		t.Fatalf("err = %v", err)
	}
	// the run died before it could note anything more than that the transaction was signed
	lines := strings.Split(strings.TrimRight(r.journalText(), "\n"), "\n")
	var keep []string
	for _, l := range lines {
		if !strings.Contains(l, " open-unknown ") {
			keep = append(keep, l)
		}
	}
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(strings.Join(keep, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ask(t, fastOptions("q")); err == nil {
		t.Fatal("a second opening was accepted while the first is in the mempool")
	}
	if r.f.accepted != 1 {
		t.Fatalf("%d transactions were accepted, want only the first", r.f.accepted)
	}
}

// An opening whose sequence an included opening took is closed by the run that reads it, and not
// looked at again. (Past its timeout height it is only marked; the proof is the sequence.)
func TestAskDoesNotLookAgainAtAnOpeningItClosedOnProof(t *testing.T) {
	r := newRig(t, 100, nil)
	line := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00") + " devdeadbeef open-released tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400 limit=50\n"
	signed := strings.Replace(line, "open-released", "open-signed", 1)
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(signed+line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ask(t, fastOptions("q")); err != nil { // signed at its sequence: takes the slot
		t.Fatal(err)
	}
	if strings.Contains(r.journalText(), "devdeadbeef open-abandoned ") {
		t.Fatalf("the entry was closed before a proof:\n%s", r.journalText())
	}
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.journalText(), "devdeadbeef open-abandoned ") {
		t.Fatalf("journal:\n%s", r.journalText())
	}
	before := r.f.requests("job/devdeadbeef")
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatal(err)
	}
	if got := r.f.requests("job/devdeadbeef"); got != before {
		t.Fatalf("a closed opening was looked up again (%d requests)", got-before)
	}
}

// The race the release must survive: the transaction A of an earlier run lands in a block between
// the moment the run reads the account to release it and the moment it signs its own opening. The
// new opening is signed at the sequence the release rests on, and refused when the account shows
// another: the escrow of A is the only one.
func TestAskSignsTheNextOpeningAtTheReleasedSequenceOnly(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.holdBlocks = true
		f.lieAtCheck = func(settle bool) bool { return !settle }
	})
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || out == nil {
		t.Fatalf("err = %v", err)
	}
	first := out.JobID
	r.f.mu.Lock()
	r.f.lieAtCheck = nil
	fired := false
	r.f.onAccountRead = func() {
		if !fired && strings.Contains(r.journalText(), first+" open-released ") {
			fired = true
			r.f.mine() // A lands now
		}
	}
	r.f.mu.Unlock()
	_, err = r.ask(t, fastOptions("q"))
	if !fired {
		t.Fatal("the window was not reached: the opening was never released")
	}
	if err == nil || !strings.Contains(err.Error(), "sequence") {
		t.Fatalf("the opening signed after A landed was not refused: %v", err)
	}
	if len(r.f.jobs) != 1 || r.f.accepted != 1 {
		t.Fatalf("%d jobs, %d transactions accepted: want the one escrow of A", len(r.f.jobs), r.f.accepted)
	}
	// the next run finds A, says so, and a new question is its own business
	r.f.mu.Lock()
	r.f.onAccountRead = nil
	r.f.holdBlocks = false
	r.f.mu.Unlock()
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatalf("run after A landed: %v", err)
	}
	if !strings.Contains(r.journalText(), first+" opened found later") || len(r.f.jobs) != 2 {
		t.Fatalf("jobs %d, journal:\n%s", len(r.f.jobs), r.journalText())
	}
}

// An opening of a later run, refused by the node that holds the first one, is closed once the first
// is known to have taken the sequence: no day of waiting for a transaction that can never land.
func TestAskClosesAnOpeningWhoseSequenceAnIncludedOpeningTook(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.holdBlocks = true
		f.lieAtCheck = func(settle bool) bool { return !settle }
	})
	out, err := r.ask(t, fastOptions("q"))
	if err == nil || out == nil {
		t.Fatalf("err = %v", err)
	}
	first := out.JobID
	r.f.mu.Lock()
	r.f.lieAtCheck = nil
	r.f.mu.Unlock()
	out2, err := r.ask(t, fastOptions("q")) // released, signed at the same sequence, refused (code 32)
	if err == nil || out2 == nil {
		t.Fatalf("err = %v", err)
	}
	second := out2.JobID
	r.f.mu.Lock()
	r.f.mine()
	r.f.holdBlocks = false
	r.f.mu.Unlock()
	if _, err := r.ask(t, fastOptions("q")); err != nil {
		t.Fatalf("third run: %v", err)
	}
	j := r.journalText()
	if !strings.Contains(j, first+" opened found later") || !strings.Contains(j, second+" open-abandoned ") || len(r.f.jobs) != 2 {
		t.Fatalf("jobs %d, journal:\n%s", len(r.f.jobs), j)
	}
}

// The same, for an opening that was signed and answered "refused": its sequence being passed is the
// node's word only, so it is not let go, and no transaction is signed against it.
func TestAskDoesNotReleaseARefusedOpeningWhoseSequenceIsReportedAhead(t *testing.T) {
	r := newRig(t, 100, func(f *fakeNet) {
		f.holdBlocks = true
		f.lieAtCheck = func(settle bool) bool { return !settle }
	})
	if out, err := r.ask(t, fastOptions("q")); err == nil || out == nil {
		t.Fatalf("err = %v", err)
	}
	r.f.mu.Lock()
	r.f.lieAtCheck = nil
	r.f.accts[r.d.addr].seq += 5
	r.f.mu.Unlock()
	if _, err := r.ask(t, fastOptions("q")); err == nil || !strings.Contains(err.Error(), "earlier run") {
		t.Fatalf("an opening whose sequence is only reported passed was let go: %v", err)
	}
	if r.f.accepted != 1 || strings.Contains(r.journalText(), " open-released ") {
		t.Fatalf("accepted %d, journal:\n%s", r.f.accepted, r.journalText())
	}
}

// Two pending openings at different sequences: whichever the account is at, one of them could still
// be the next transaction and the other the one after it. Nothing is opened.
func TestAskOpensNothingWhilePendingOpeningsSitAtDifferentSequences(t *testing.T) {
	r := newRig(t, 100, nil)
	at := r.d.journal.now().UTC().Format("2006-01-02T15:04:05Z07:00")
	j := at + " deva open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400\n" +
		at + " devb open-signed tx=" + strings.Repeat("CD", 32) + " seq=1 fee_udndr=400\n"
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(j), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ask(t, fastOptions("q")); err == nil || !strings.Contains(err.Error(), "earlier run") || r.f.accepted != 0 {
		t.Fatalf("err %v, %d transactions accepted", err, r.f.accepted)
	}
	// the same two at one sequence are one opening's worth of risk: the opening pinned there is allowed
	j = at + " deva open-signed tx=" + strings.Repeat("AB", 32) + " seq=0 fee_udndr=400\n" +
		at + " devb open-signed tx=" + strings.Repeat("CD", 32) + " seq=0 fee_udndr=400\n"
	if err := os.WriteFile(filepath.Join(r.dir, "journal.log"), []byte(j), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := r.ask(t, fastOptions("q")); err != nil || !out.Settled {
		t.Fatalf("two pending openings at one sequence blocked the pinned one: %v", err)
	}
}
