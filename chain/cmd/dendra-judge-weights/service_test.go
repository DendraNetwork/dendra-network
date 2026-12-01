package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
)

// The service against the real keeper (node_keeper_test.go): what it signs, the chain takes, and nothing else.

// seedJuries: m1 and m2 hold units; jobA is a sealed jury in its commit phase, anchored on m3 and m4, with a seal from
// m5 (a seat that undeclared still reveals: x/jobs/keeper/msg_server_verdict.go::RevealVerdict reads no MinerJudge);
// jobB concluded (no round) and jobA__redo has no round either: their seats earn nothing more.
func seedJuries(n *keeperNode) {
	n.setUnits("m1", 2)
	n.setUnits("m2", 1)
	n.openJury("jobA", "m3, m4", "m5")
	n.anchor("jobB", "m9", "m8")
	n.anchor("jobA__redo", "m7")
	if err := n.k.MinerJudge.Set(n.ctx, "m6"); err != nil { // declared, seated nowhere: not listed
		n.t.Fatal(err)
	}
	n.block()
}

func (n *keeperNode) listOf(period uint64) map[string]uint64 {
	out := map[string]uint64{}
	err := n.k.JudgeWeights.Walk(n.ctx, collections.NewPrefixedPairRange[uint64, string](period), func(k collections.Pair[uint64, string], w uint64) (bool, error) {
		out[k.K2()] = w
		return false, nil
	})
	if err != nil {
		n.t.Fatal(err)
	}
	return out
}

func keys(m map[string]uint64) string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func TestService_RootThenListOnTime(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	s := newTestService(t, n, key)
	ctx := context.Background()

	res := s.pass(ctx) // height 2: boundary 100, root due, list not yet
	if res.err != nil || res.sent != actRoot || res.plan.boundary != testE {
		t.Fatalf("first pass: %+v", res)
	}
	n.block()
	if res = s.pass(ctx); res.fate != fateOnTime || res.fateOf != actRoot {
		t.Fatalf("root fate: %+v", res)
	}
	root, err := n.k.JudgeTrapRoots.Get(n.ctx, testE)
	want, _ := trapRoot(testE, nil)
	if err != nil || root != want {
		t.Fatalf("root on chain %q %v, want %q", root, err, want)
	}

	n.to(testE - testMargin - 1)
	if res = s.pass(ctx); res.err != nil || res.sent != actNone {
		t.Fatalf("before the window: %+v", res)
	}
	n.to(testE - testMargin)
	res = s.pass(ctx)
	if res.err != nil || res.sent != actList || res.entries != 5 {
		t.Fatalf("in the window: %+v", res)
	}
	n.block()
	if res = s.pass(ctx); res.fate != fateOnTime || res.fateOf != actList {
		t.Fatalf("list fate: %+v", res)
	}
	last, err := n.k.JudgeWeightsPeriod.Get(n.ctx)
	if err != nil || last != testE {
		t.Fatalf("last period %d %v", last, err)
	}
	l := n.listOf(testE)
	if got := keys(l); got != "m1,m2,m3,m4,m5" {
		t.Fatalf("listed %s, want m1..m5 (units, open seats, the seal of a seat; not m6, m7, m8, m9)", got)
	}
	for id, w := range l {
		if w != uniformWeight {
			t.Fatalf("%s weighs %d", id, w)
		}
	}
	sent := n.broadcasts
	n.to(testE - 3)
	if res = s.pass(ctx); res.err != nil || res.sent != actNone || n.broadcasts != sent {
		t.Fatalf("posted twice: %+v", res)
	}
	n.to(testE + 1)
	if res = s.pass(ctx); !res.report.read || res.report.listAt != testE || res.report.boundary != testE {
		t.Fatalf("boundary report: %+v", res.report)
	}
	if findings, err := verifyPeriod(ctx, reader{n: n}, testE); err != nil || len(findings) != 0 {
		t.Fatalf("verify: %v %v", findings, err)
	}
}

// A list a block includes at the boundary is late: the boundary was paid with the list before (C3).
func TestService_LateListReadsLate(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	s := newTestService(t, n, key)
	ctx := context.Background()
	n.to(testE - 2)
	n.holdBlocks = 1 // taken at B-2, held one block: included at B
	if res := s.pass(ctx); res.err != nil || res.sent != actList {
		t.Fatalf("%+v", res)
	}
	n.to(testE + 1)
	var late bool
	for i := 0; i < 3; i++ {
		r := s.pass(ctx)
		if r.fateOf == actList {
			late = r.fate == fateLate
		}
		if r.report.read && r.report.listAt == testE {
			t.Fatalf("the boundary reads as paid with its own list")
		}
		n.block()
	}
	if !late {
		t.Fatal("a list included at the boundary did not read late")
	}
}

// What the service must never sign.
func TestService_SignsNothing(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		mut  func(*keeperNode, *service)
		want string
	}{
		{"another signer", func(n *keeperNode, s *service) {
			p, _ := n.k.Params.Get(n.ctx)
			p.JudgeWeightsSigner = "dendra1" + strings.Repeat("q", 38) // no account of anyone: a string the chain never signs with
			_ = n.k.Params.Set(n.ctx, p)
			n.block()
		}, "not judge_weights_signer"},
		{"a head the store does not hold", func(n *keeperNode, s *service) { n.heightLie = 1_000_000 }, "refused"},
		{"another chain", func(n *keeperNode, s *service) { s.cfg.chainID = "dendra-mainnet-1" }, "serves chain"},
		{"fee above the bound", func(n *keeperNode, s *service) { n.gasUsed = 1_000_000_000 }, "above the bound"},
		{"balance below the fee", func(n *keeperNode, s *service) { n.balances[s.addr] = 10 }, "below the fee"},
		{"the chain refuses it", func(n *keeperNode, s *service) { n.refuseSimNow = true }, "in simulation"},
		{"stalled clock", func(n *keeperNode, s *service) {
			base := s.now
			s.now = func() time.Time { return base().Add(time.Hour) }
		}, "local clock"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			key, addr := testKey(t)
			n := newKeeperNode(t, addr)
			seedJuries(n)
			n.to(testE - testMargin)
			s := newTestService(t, n, key)
			c.mut(n, s)
			res := s.pass(ctx)
			if res.err == nil || !strings.Contains(res.err.Error(), c.want) || n.broadcasts != 0 {
				t.Fatalf("%+v (broadcasts %d), want %q", res, n.broadcasts, c.want)
			}
		})
	}
}

// A block committed between the store reads: nothing is signed from a mixed state, the next pass is.
func TestService_BlockDuringRead(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	n.to(testE - testMargin)
	s := newTestService(t, n, key)
	n.appCalls, n.bumpOnCall = 0, 2
	res := s.pass(context.Background())
	if res.err != nil || res.sent != actNone || n.broadcasts != 0 || !strings.Contains(res.plan.note, "during the read") {
		t.Fatalf("%+v", res)
	}
	n.bumpOnCall = 0
	if res = s.pass(context.Background()); res.sent != actList {
		t.Fatalf("next pass: %+v", res)
	}
}

// An answer lost after the node took the transaction: its fate is read by hash, nothing is signed again.
func TestService_AnswerLost(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	n.to(testE - testMargin)
	s := newTestService(t, n, key)
	ctx := context.Background()
	n.dropAnswer = true
	if res := s.pass(ctx); res.err != nil || res.sent != actList || s.pending == nil {
		t.Fatalf("%+v", res)
	}
	if res := s.pass(ctx); n.broadcasts != 1 || res.sent != actNone {
		t.Fatalf("signed again while in flight: %+v", res)
	}
	n.block()
	if res := s.pass(ctx); res.fate != fateOnTime || n.broadcasts != 1 {
		t.Fatalf("%+v", res)
	}
}

// A sequence the node refuses (a transaction of this key in flight from a previous run) is refused, and the next
// pass, once it is in a block, reads the chain again and signs nothing twice.
func TestService_SequenceInFlight(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	n.to(testE - testMargin)
	first := newTestService(t, n, key)
	ctx := context.Background()
	if res := first.pass(ctx); res.sent != actList {
		t.Fatalf("%+v", res)
	}
	second := newTestService(t, n, key) // a restart: nothing in memory
	n.seqLag = 1                        // the committed state the queries read is one transaction behind the mempool's
	res := second.pass(ctx)
	if res.err == nil || !strings.Contains(res.err.Error(), "code 32") {
		t.Fatalf("%+v", res)
	}
	n.seqLag = 0
	n.block()
	if res = second.pass(ctx); res.err != nil || res.sent == actList {
		t.Fatalf("after the block: %+v", res) // the root, still due, may go
	}
	if got := keys(n.listOf(testE)); got != "m1,m2,m3,m4,m5" {
		t.Fatalf("list %s", got)
	}
}

// verify finds a judge with units the list left out, and a weight other than the uniform one.
func TestVerify_Findings(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	n.to(testE - testMargin)
	s := newTestService(t, n, key)
	ctx := context.Background()
	s.pass(ctx)
	n.block()
	s.pass(ctx)
	n.setUnits("m6", 1) // m6 earns after the snapshot (it cannot on a real chain: this is the finding verify reads)
	_ = n.k.JudgeWeights.Set(n.ctx, collections.Join(uint64(testE), "m1"), 5000)
	n.to(testE + 1)
	findings, err := verifyPeriod(ctx, reader{n: n}, testE)
	if err != nil {
		t.Fatal(err)
	}
	all := fmt.Sprint(findings)
	for _, want := range []string{"judge m6 had 1 units", "judge m1 has weight 5000", "no trap root"} {
		if !strings.Contains(all, want) {
			t.Fatalf("findings %v, want %q", findings, want)
		}
	}
	if _, err := verifyPeriod(ctx, reader{n: n}, 2*testE); err == nil {
		t.Fatal("a boundary not passed verified")
	}
}

// raceNode runs a block's writes once, right after the first prefix read of a pass: the node executes a block (a
// prefix read already sees it) while abci_info still reports the height before, so the after-read check passes.
type raceNode struct {
	*keeperNode
	hook func()
	done bool
}

func (f *raceNode) Query(ctx context.Context, path string, data []byte, height int64) ([]byte, error) {
	v, err := f.keeperNode.Query(ctx, path, data, height)
	if !f.done && path == jobsSubspacePath {
		f.done = true
		f.hook()
	}
	return v, err
}

// A jury concludes between two prefix reads: its jurors move from the open seats to the units, and every one of them
// is listed (the reading order of read.go::readCandidates).
func TestService_JuryConcludesDuringTheRead(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	n.to(testE - testMargin)
	s := newTestService(t, n, key)
	s.r = reader{n: &raceNode{keeperNode: n, hook: func() {
		for _, m := range []string{"m3", "m4", "m5"} {
			n.setUnits(m, 1)
		}
		_ = n.k.VerdictRounds.Remove(n.ctx, "jobA")
		_ = n.k.AuditCommittee.Remove(n.ctx, "jobA")
		_ = n.k.VerdictSeals.Remove(n.ctx, collections.Join("jobA", "m5"))
	}}}
	if res := s.pass(context.Background()); res.sent != actList {
		t.Fatalf("%+v", res)
	}
	n.block()
	if got := keys(n.listOf(testE)); got != "m1,m2,m3,m4,m5" {
		t.Fatalf("listed %s: a juror who revealed during the read was left out", got)
	}
}

// A node that refuses every transaction it takes makes the key sign at most three times for one boundary (a fee
// drain is bounded by three fees an action and a boundary).
func TestService_SignsAtMostThreePerBoundary(t *testing.T) {
	key, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	n.to(testE - testMargin)
	s := newTestService(t, n, key)
	n.seqLag = 1 // every broadcast refused with code 32
	var last passResult
	for i := 0; i < 6; i++ {
		last = s.pass(context.Background())
	}
	if n.broadcasts != 3 || last.err == nil || !strings.Contains(last.err.Error(), "already signed") {
		t.Fatalf("broadcasts %d, last %+v", n.broadcasts, last)
	}
}
