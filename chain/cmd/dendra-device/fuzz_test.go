package main

// A randomized bench for the money path against a node that lies in every way the client knows of.
// Each scenario is a short series of runs of the client, on a fresh fake network, with hazards drawn
// from a fixed seed before every run: the CheckTx code announced, a lost reply, a block that comes
// late or at any request, a job record or a transaction the node hides, a sequence reported too
// high, too low or right, a node that does not know the transactions waiting in the mempool, and
// between runs a block, an eviction (the evicted transaction is held by someone and may come back at
// any time, even after a day), a jump of the clock.
//
// The node also lies about the height (honest, far ahead, behind, flapping, jumpy), and just before
// the k-th read of each kind the client makes (account, height, a job, a transaction) a block, or two,
// may land, bringing back what a holder kept.
//
// What it checks, after every run and at the end of every scenario once every held transaction has
// had its chance:
//   - a run never lets a node take more than --max-dndr (fees and escrow of the transactions that
//     passed CheckTx during the run);
//   - the network keeps the truth itself: every open-job transaction it accepted, its sequence, its
//     timeout height, and, from its own records, whether it was included. Two openings of one account
//     may both be escrows only if the client had read the first as included when the second arrived
//     (fakeNet.openViolations). The client's closing of an entry, expired or abandoned, is judged by
//     what became of the transaction, never by what the journal says it believed.
//
// DENDRA_FUZZ_SECONDS bounds the time (default 45 s), DENDRA_FUZZ_SEED changes the seed, and
// DENDRA_FUZZ_ONLY=<n> replays scenario n alone, verbosely.

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fuzzStats struct {
	scenarios, runs, settled, blocked, refused, pinned, landedAfter, evicted, jumps int
}

func fuzzEnvInt(name string, def int64) int64 {
	if v, err := strconv.ParseInt(os.Getenv(name), 10, 64); err == nil {
		return v
	}
	return def
}

func fuzzOptions(prompt string) options {
	o := tightOptions(prompt)
	o.TxWait, o.Poll = 30*time.Millisecond, 3*time.Millisecond
	o.CommitteeWait, o.AnswerWait, o.CommitWait = 400*time.Millisecond, 1500*time.Millisecond, 400*time.Millisecond
	return o
}

// holders keeps what the nodes evicted: someone still holds it and may send it again.
type holders struct{ txs []pendingTx }

// openedJobs is the set of jobs the client's journal shows as opened, that is, read on chain under
// the client's own proof. It is the one thing the bench takes from the journal, and it takes it at
// the moment each opening reaches the network (fakeNet.snapshotOpened); the judgement itself is the
// network's (fakeNet.openViolations).
func openedJobs(r *rig) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(r.journalText(), "\n") {
		if f := strings.SplitN(line, " ", 4); len(f) >= 3 && f[2] == "opened" {
			out[f[1]] = true
		}
	}
	return out
}

func fuzzScenario(t *testing.T, seed int64, st *fuzzStats, verbose bool) {
	rng := rand.New(rand.NewSource(seed))
	r := newRig(t, 100, func(f *fakeNet) { f.minGas = gasPriceOne })
	clock := time.Now()
	r.d.journal.now = func() time.Time { return clock }
	var held holders
	f := r.f
	evict := func() { // under the lock
		held.txs = append(held.txs, f.mempool...)
		st.evicted += len(f.mempool)
		f.mempool = nil
	}
	reinject := func() { // under the lock: a holder sends back what it kept
		f.mempool = append(f.mempool, held.txs...)
		held.txs = nil
	}
	check := func(when string) {
		t.Helper()
		f.mu.Lock()
		bad := f.openViolations()
		f.mu.Unlock()
		if len(bad) > 0 {
			t.Fatalf("scenario seed %d, %s: %s\njournal:\n%s", seed, when, strings.Join(bad, "; "), r.journalText())
		}
	}
	sticky := rng.Float64() < 0.5
	// one scenario in four is a race, the one a patient adversary would build: the first run leaves an
	// opening pending and the node evicts it, then a node that reports the chain far ahead, and a block
	// that brings the opening back between two of the client's account reads
	race := rng.Float64() < 0.25
	h := drawHazards(rng, sticky)
	runs := 2 + rng.Intn(6)
	for n := 0; n < runs; n++ {
		if !sticky {
			h = drawHazards(rng, sticky)
		}
		if race {
			h = hazards{lieOpen: n == 0 || rng.Float64() < 0.3, drop: rng.Float64() < 0.5, hold: true}
			if n > 0 {
				h.heightLie = 1
			}
		}

		sent := f.applyHazards(h, rng, race && n > 0, reinject)
		checkFuzzSpend(t, r, seed, n, sent, st, verbose)
		check(fmt.Sprintf("after run %d", n))

		// what happens between two runs
		f.mu.Lock()
		switch d := rng.Float64(); {
		case race && n == 0:
			evict()
		case d < 0.4:
			f.mine()
			st.landedAfter++
		case d < 0.55:
			evict()
		case d < 0.65:
			evict()
			clock = clock.Add(25 * time.Hour)
			f.pass(18000) // 25 h of blocks at the chain's 5 s cadence
			st.jumps++
		case d < 0.8:
			f.pass(rng.Intn(2*openTimeoutBlocks + 500)) // anywhere around the timeout height
		}
		f.mu.Unlock()
		check(fmt.Sprintf("between runs %d and %d", n, n+1))
	}
	// the end: every held transaction is sent again, and the blocks come
	f.mu.Lock()
	reinject()
	f.holdBlocks, f.blockAfter = false, 0
	f.mine()
	reinject()
	f.mine()
	f.mu.Unlock()
	st.pinned += strings.Count(r.journalText(), " open-released ")
	check("at the end")
	if verbose {
		t.Logf("journal:\n%s", r.journalText())
	}
}

type hazards struct {
	lieOpen, lieAll, drop, hold, hideJobs, hideTxs, ignorePending, noEffect bool
	blockAfter                                                              int
	seqLie                                                                  int64
	heightLie                                                               int // 0 honest, 1 far ahead, 2 behind, 3 flapping, 4 jumpy
}

func drawHazards(rng *rand.Rand, sticky bool) hazards {
	// a node that keeps one character is drawn with the heavier odds
	p := 0.2
	if sticky {
		p = 0.6
	}
	h := hazards{lieOpen: rng.Float64() < p+0.1, drop: rng.Float64() < p, hideJobs: rng.Float64() < p, hideTxs: rng.Float64() < p,
		ignorePending: rng.Float64() < p, noEffect: rng.Float64() < 0.1,
		seqLie:    []int64{0, 0, 0, 0, 1, 5, -1}[rng.Intn(7)],
		heightLie: []int{0, 0, 1, 1, 2, 3, 4}[rng.Intn(7)]}
	h.lieAll = !h.lieOpen && rng.Float64() < 0.1
	switch rng.Intn(4) {
	case 1:
		h.blockAfter = 1 + rng.Intn(6)
	case 2, 3:
		h.hold = true
	}
	return h
}

func (f *fakeNet) applyHazards(h hazards, rng *rand.Rand, race bool, reinject func()) uint64 {
	f.mu.Lock()
	f.lieAtCheck, f.dropReply, f.holdBlocks, f.blockAfter, f.blockIn = nil, h.drop, h.hold, h.blockAfter, 0
	if h.lieOpen {
		f.lieAtCheck = func(settle bool) bool { return !settle }
	} else if h.lieAll {
		f.lieAtCheck = func(settle bool) bool { return true }
	}
	f.hideJobs, f.hideTxs, f.ignorePending, f.settleNoEffect, f.seqLie = h.hideJobs, h.hideTxs, h.ignorePending, h.noEffect, h.seqLie

	defer f.mu.Unlock()
	f.scheduleBlocks(rng, race, reinject)
	// what the node says the height is
	flip := 0
	switch h.heightLie {
	case 1:
		f.heightFn = func() int { return f.height + 100000 }
	case 2:
		f.heightFn = func() int { return max(1, f.height-3000) }
	case 3:
		f.heightFn = func() int { flip++; return max(1, f.height+(flip%2)*100000-(1-flip%2)*3000) }
	case 4:
		f.heightFn = func() int { flip++; return f.height + (flip*7919)%5000 - 2500 }
	default:
		f.heightFn = nil
	}
	if rng.Float64() < 0.2 {
		reinject()
	}

	return f.sentUdndr
}

func (f *fakeNet) scheduleBlocks(rng *rand.Rand, race bool, reinject func()) {
	// a block at the n-th request of the run (any point of it), or at the k-th account read
	mineAt, accountAt, reads, reqs := 0, 0, 0, 0
	if f.holdBlocks && rng.Float64() < 0.7 {
		mineAt = 1 + rng.Intn(70)
	}
	if rng.Float64() < 0.3 {
		accountAt = 1 + rng.Intn(4)
	}
	// a block (or two, an empty one after) just before the k-th read of each kind the client makes:
	// the account, the height, a job, a transaction. The blocks may bring back what a holder kept.
	type strike struct {
		at, blocks int
		bring      bool
	}
	kinds := map[string]*strike{}
	kindOf := func(p string) string {
		switch {
		case strings.HasPrefix(p, "/cosmos/auth/v1beta1/account_info/"):
			return "account"
		case p == "/cosmos/base/tendermint/v1beta1/blocks/latest":
			return "height"
		case strings.HasPrefix(p, "/dendra/jobs/v1/job/"):
			return "job"
		case strings.HasPrefix(p, "/cosmos/tx/v1beta1/txs/"):
			return "tx"
		}
		return ""
	}
	for _, k := range []string{"account", "height", "job", "tx"} {
		if rng.Float64() < 0.45 {
			kinds[k] = &strike{at: 1 + rng.Intn(3), blocks: 1 + rng.Intn(2), bring: rng.Float64() < 0.6}
		}
	}
	if race {
		kinds["account"] = &strike{at: 1 + rng.Intn(3), blocks: 1 + rng.Intn(2), bring: true}
	}
	seen := map[string]int{}
	f.onRequest = func() {
		if reqs++; mineAt > 0 && reqs == mineAt {
			f.mine()
		}
		k := kindOf(f.restPaths[len(f.restPaths)-1])
		if st := kinds[k]; st != nil && k != "" {
			if seen[k]++; seen[k] == st.at {
				if st.bring {
					reinject()
				}
				for i := 0; i < st.blocks; i++ {
					f.mine()
				}
			}
		}
	}
	f.onAccountRead = func() {
		if reads++; accountAt > 0 && reads == accountAt {
			f.mine()
		}
	}
}

func checkFuzzSpend(t *testing.T, r *rig, seed int64, n int, sent uint64, st *fuzzStats, verbose bool) {
	t.Helper()
	f := r.f
	o := fuzzOptions("q")
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	out, err := r.d.ask(ctx, o)
	cancel()
	st.runs++
	switch {
	case err == nil && out != nil && out.Settled:
		st.settled++
	case err != nil && strings.Contains(err.Error(), "earlier run"):
		st.blocked++
	case err != nil && strings.Contains(err.Error(), "refused"):
		st.refused++
	}
	f.mu.Lock()
	spent := f.sentUdndr - sent
	f.onRequest, f.onAccountRead, f.heightFn = nil, nil, nil
	f.mu.Unlock()
	if verbose {
		t.Logf("run %d: err=%v settled=%v sent=%d jobs=%d", n, err, out != nil && out.Settled, spent, len(f.jobs))
	}
	if spent > o.MaxCost {
		t.Fatalf("scenario seed %d run %d: the node was given %d udndr, --max-dndr was %d\njournal:\n%s", seed, n, spent, o.MaxCost, r.journalText())
	}
	if out != nil && out.Escrow+out.OpenFee+out.SettleFee > o.MaxCost {
		t.Fatalf("scenario seed %d run %d: the client's own account is %d, above %d", seed, n, out.Escrow+out.OpenFee+out.SettleFee, o.MaxCost)
	}
}

func TestFuzzOpeningsAgainstALyingNode(t *testing.T) {
	seed := fuzzEnvInt("DENDRA_FUZZ_SEED", 20261210)
	var st fuzzStats
	if only := fuzzEnvInt("DENDRA_FUZZ_ONLY", -1); only >= 0 {
		t.Run("only", func(t *testing.T) { fuzzScenario(t, seed+only, &st, true) })
		return
	}
	budget := time.Duration(fuzzEnvInt("DENDRA_FUZZ_SECONDS", 45)) * time.Second
	if testing.Short() {
		budget = 8 * time.Second
	}
	deadline := time.Now().Add(budget)
	for i := int64(0); time.Now().Before(deadline); i++ {
		ok := t.Run(fmt.Sprintf("scenario-%d", i), func(t *testing.T) { fuzzScenario(t, seed+i, &st, false) })
		st.scenarios++
		if !ok {
			t.Logf("replay with DENDRA_FUZZ_SEED=%d DENDRA_FUZZ_ONLY=%d", seed, i)
			return
		}
	}
	t.Logf("%d scenarios, %d runs (settled %d, blocked %d, refused %d), %d openings let go at a pinned sequence, %d blocks between runs, %d transactions evicted and sent again, %d clock jumps",
		st.scenarios, st.runs, st.settled, st.blocked, st.refused, st.pinned, st.landedAfter, st.evicted, st.jumps)
	minRuns := 500
	if testing.Short() {
		minRuns = 200
	}
	if st.runs < minRuns {
		t.Fatalf("only %d runs in %s: the bench did not run long enough to mean anything", st.runs, budget)
	}
}
