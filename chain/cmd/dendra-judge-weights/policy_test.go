package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The list and the root (README.md).

func ids(l list) []string {
	out := make([]string, len(l.entries))
	for i, e := range l.entries {
		out[i] = e.MinerId
	}
	return out
}

func TestUniformList_UnitsThenSeats(t *testing.T) {
	c := candidates{
		units: map[string]uint64{"a": 2, "b": 5, "c": 0, "": 9},
		seats: map[string]bool{"c": true, "d": true, "b": true, "e": false},
	}
	l := uniformList(c)
	got := fmt.Sprint(ids(l))
	if got != "[b a c d]" {
		t.Fatalf("order %s, want [b a c d]: units first (most first), then open seats by id; no empty id, no unseated zero", got)
	}
	for _, e := range l.entries {
		if e.WeightBps != uniformWeight {
			t.Fatalf("%s weighs %d", e.MinerId, e.WeightBps)
		}
	}
	if l.cutHolders != 0 || l.cutSeats != 0 {
		t.Fatal("nothing should be cut")
	}
}

func TestUniformList_EqualUnitsByID(t *testing.T) {
	l := uniformList(candidates{units: map[string]uint64{"z": 3, "m": 3, "a": 3}})
	if got := fmt.Sprint(ids(l)); got != "[a m z]" {
		t.Fatalf("order %s", got)
	}
}

// The cap cuts the open seats before any judge with units, and counts what it cut.
func TestUniformList_CapCutsSeatsFirst(t *testing.T) {
	c := candidates{units: map[string]uint64{}, seats: map[string]bool{}}
	for i := 0; i < maxEntries+1; i++ {
		c.units[fmt.Sprintf("u%04d", i)] = uint64(i + 1)
	}
	for i := 0; i < 5; i++ {
		c.seats[fmt.Sprintf("s%d", i)] = true
	}
	l := uniformList(c)
	if len(l.entries) != maxEntries {
		t.Fatalf("%d entries", len(l.entries))
	}
	if l.cutHolders != 1 || l.cutSeats != 5 {
		t.Fatalf("cut %d holders, %d seats; want 1 and 5", l.cutHolders, l.cutSeats)
	}
	if l.entries[maxEntries-1].MinerId != "u0001" {
		t.Fatalf("the last kept is %s: the fewest units are cut first", l.entries[maxEntries-1].MinerId)
	}
	under := uniformList(candidates{units: map[string]uint64{"u": 1}, seats: c.seats})
	if len(under.entries) != 6 || under.cutSeats != 0 {
		t.Fatal("under the cap, every seat is listed")
	}
}

func TestTrapRoot_PublishedFormat(t *testing.T) {
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	r, err := trapRoot(17280, nil)
	if err != nil || r != sum("dendra-judge-traps/v1\nperiod=17280\n") {
		t.Fatalf("empty root %s %v", r, err)
	}
	r2, err := trapRoot(17280, []string{"j2", "j1", "j2"})
	if err != nil || r2 != sum("dendra-judge-traps/v1\nperiod=17280\nj1\nj2\n") {
		t.Fatalf("root of traps %s %v: sorted, each once", r2, err)
	}
	other, _ := trapRoot(34560, nil)
	if other == r {
		t.Fatal("two periods share a root")
	}
	if len(r) != 64 || r != fmt.Sprintf("%x", mustHex(t, r)) {
		t.Fatal("the root must be 64 lowercase hex characters (x/jobs/types::IsLowerHex)")
	}
	for _, bad := range [][]string{{"a\nb"}, {""}, {"x\r"}} {
		if _, err := trapRoot(1, bad); err == nil {
			t.Fatalf("trap %q accepted", bad)
		}
	}
	if _, err := trapRoot(0, nil); err == nil {
		t.Fatal("period 0 accepted")
	}
}

func mustHex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The cap is the chain's own: the keeper's message server takes a full list and refuses one entry more
// (x/jobs/keeper/msg_server_judge_weights.go::maxJudgeWeightEntries).
func TestCap_IsTheChains(t *testing.T) {
	_, addr := testKey(t)
	n := newKeeperNode(t, addr)
	post := func(period uint64, count int) error {
		msg := &jobstypes.MsgPostJudgeWeights{Signer: addr, Period: period}
		for i := 0; i < count; i++ {
			msg.Entries = append(msg.Entries, jobstypes.JudgeWeight{MinerId: fmt.Sprintf("j%05d", i), WeightBps: uniformWeight})
		}
		_, err := n.srv.PostJudgeWeights(n.ctx, msg)
		return err
	}
	if err := post(testE, maxEntries); err != nil {
		t.Fatalf("a list of %d refused: %v", maxEntries, err)
	}
	if err := post(2*testE, maxEntries+1); err == nil {
		t.Fatalf("a list of %d accepted: the cap is below the chain's", maxEntries+1)
	}
}
