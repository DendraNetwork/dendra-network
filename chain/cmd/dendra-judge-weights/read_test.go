package main

import (
	"context"
	"strings"
	"testing"

	"cosmossdk.io/collections"
)

// The reader against the bytes of the SDK's own iavl store, written by the keeper's own collections.

func TestReader_DecodesTheChainStore(t *testing.T) {
	_, addr := testKey(t)
	n := newKeeperNode(t, addr)
	seedJuries(n)
	n.openJury("job1", "s1,,s2 ")        // members as the keeper splits them (judge.go::anchoredSeats)
	n.anchor("job10", "x1", "x2")        // shares job1's bytes, has no round
	n.openJury("job1__redo", "r1", "r2") // a redo jury has its own round
	if err := n.k.JudgeWeightsPeriod.Set(n.ctx, 40); err != nil {
		t.Fatal(err)
	}
	_ = n.k.JudgeWeights.Set(n.ctx, collections.Join(uint64(40), "w1"), 10000)
	_ = n.k.JudgeWeights.Set(n.ctx, collections.Join(uint64(40), "w2"), 7)
	_ = n.k.JudgeWeights.Set(n.ctx, collections.Join(uint64(41), "w3"), 1)
	_ = n.k.JudgeTrapRoots.Set(n.ctx, 40, strings.Repeat("0f", 32))
	n.block()
	h := n.version()
	r := reader{n: n}
	ctx := context.Background()

	c, err := r.readCandidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c.units["m1"] != 2 || c.units["m2"] != 1 || len(c.units) != 2 {
		t.Fatalf("units %v", c.units)
	}
	if s := keys(toUnits(c.seats)); s != "m3,m4,m5,r1,r2,s1,s2" {
		t.Fatalf("seats %s", s)
	}
	if last, err := r.lastPeriod(ctx, h); err != nil || last != 40 {
		t.Fatalf("last %d %v", last, err)
	}
	if root, ok, err := r.trapRootAt(ctx, h, 40); err != nil || !ok || root != strings.Repeat("0f", 32) {
		t.Fatalf("root %q %v %v", root, ok, err)
	}
	if _, ok, err := r.trapRootAt(ctx, h, 41); err != nil || ok {
		t.Fatalf("absent root read as %v %v", ok, err)
	}
	w, err := r.weightsOf(ctx, 40)
	if err != nil || len(w) != 2 || w["w1"] != 10000 || w["w2"] != 7 {
		t.Fatalf("weights %v %v", w, err)
	}
	if u, err := r.unitsAt(ctx, h, "m1"); err != nil || u != 2 {
		t.Fatalf("units at %d: %d %v", h, u, err)
	}
	if u, err := r.unitsAt(ctx, h, "nobody"); err != nil || u != 0 {
		t.Fatalf("absent units %d %v", u, err)
	}
	// Before the list was written, at the version before: a point read is versioned.
	if last, err := r.lastPeriod(ctx, h-1); err != nil || last != 0 {
		t.Fatalf("last at %d: %d %v", h-1, last, err)
	}
}

func toUnits(m map[string]bool) map[string]uint64 {
	out := map[string]uint64{}
	for k := range m {
		out[k] = 1
	}
	return out
}

// A height the store does not hold answers no value, code 0 and a log: it must read as unreadable, never as "no list".
func TestReader_MissingHeightIsUnreadable(t *testing.T) {
	_, addr := testKey(t)
	n := newKeeperNode(t, addr)
	if err := n.k.JudgeWeightsPeriod.Set(n.ctx, 40); err != nil {
		t.Fatal(err)
	}
	n.block()
	r := reader{n: n}
	if _, err := r.lastPeriod(context.Background(), n.version()+5); err == nil {
		t.Fatal("a height the store does not hold read as a value")
	}
	if _, err := r.lastPeriod(context.Background(), 0); err == nil {
		t.Fatal("a point read without a height")
	}
}

// A guard on the SDK itself: a prefix read walks the latest state whatever height it is asked. The day this changes,
// the after-read check of service.go::send can be replaced by reads at the pass height.
func TestStore_SubspaceIgnoresHeight(t *testing.T) {
	_, addr := testKey(t)
	n := newKeeperNode(t, addr)
	n.setUnits("a", 1)
	n.block()
	old := n.version()
	n.setUnits("b", 1)
	n.block()
	v, err := n.Query(context.Background(), jobsSubspacePath, []byte("judge_seat_units/value/"), old)
	if err != nil {
		t.Fatal(err)
	}
	pairs, err := decodePairs(v)
	if err != nil {
		t.Fatal(err)
	}
	if len(pairs) != 2 {
		t.Fatalf("%d pairs at height %d: the prefix read now honours the height", len(pairs), old)
	}
}

func TestDecodePairs_Refuses(t *testing.T) {
	for _, b := range [][]byte{{0x08, 0x01}, {0x0a, 0x05, 0x0a}, {0x0a, 0x02, 0x1a, 0x00}} {
		if _, err := decodePairs(b); err == nil {
			t.Fatalf("% x accepted", b)
		}
	}
	if p, err := decodePairs(nil); err != nil || len(p) != 0 {
		t.Fatal("an empty prefix read is no pair")
	}
}
