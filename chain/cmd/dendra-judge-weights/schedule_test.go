package main

import (
	"math"
	"strings"
	"testing"
	"time"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// When to post, with the mainnet values (docs/ECONOMIE-MAINNET.md table): epoch_blocks 17280, verdict_commit_blocks
// 120, a margin of 60 blocks, one block every 5 seconds.

const (
	mainE      = 17280
	mainMargin = 60
	signerAddr = "dendra1signer"
)

func mainView(height int64) view {
	t0 := time.Unix(1_900_000_000, 0).UTC()
	bt := t0.Add(time.Duration(height-1) * 5 * time.Second)
	return view{
		height: height, blockTime: bt, earliestHeight: 1, earliestTime: t0, now: bt.Add(3 * time.Second),
		jobs: jobstypes.Params{JudgePayMode: jobstypes.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED, JudgeWeightsSigner: signerAddr,
			SealedVerdicts: true, VerdictCommitBlocks: 120, VerdictRevealBlocks: 60},
		emission:   emissiontypes.Params{Model: emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE, EpochBlocks: mainE},
		signer:     signerAddr,
		lastPeriod: 2 * mainE,
		rootPosted: true,
	}
}

func TestDecide_Window(t *testing.T) {
	b := int64(3 * mainE)
	cases := []struct {
		dist int64
		root bool
		want action
	}{
		{mainMargin + 1, true, actNone}, // before the window
		{mainMargin, true, actList},     // the window opens at B-margin
		{2, true, actList},              // the last height whose transaction enters below B
		{1, true, actNone},              // entering at B: after the epoch
		{mainE - 1, false, actRoot},     // the root goes as soon as the window (B-E, B] is open
		{mainMargin, false, actList},    // the list before the root when both are due
		{1, false, actNone},             // nothing at B-1
	}
	for _, c := range cases {
		v := mainView(b - c.dist)
		v.rootPosted = c.root
		p := decide(v, mainMargin)
		if p.refusal != "" || p.act != c.want || p.boundary != uint64(b) {
			t.Fatalf("dist %d root %v: %+v, want %v at %d", c.dist, c.root, p, c.want, b)
		}
	}
}

func TestDecide_PostedOnce(t *testing.T) {
	v := mainView(3*mainE - 10)
	v.lastPeriod = 3 * mainE
	if p := decide(v, mainMargin); p.act != actNone || p.refusal != "" {
		t.Fatalf("a posted list is posted again: %+v", p)
	}
	v.rootPosted = false
	if p := decide(v, mainMargin); p.act != actRoot {
		t.Fatalf("a missing root is not posted after the list: %+v", p)
	}
}

func TestDecide_FirstList(t *testing.T) {
	v := mainView(mainE - 30)
	v.lastPeriod = 0
	if p := decide(v, mainMargin); p.act != actList || p.boundary != mainE {
		t.Fatalf("first list: %+v", p)
	}
}

// Every case where nothing may be signed, and the cases where nothing is due.
func TestDecide_Refusals(t *testing.T) {
	at := int64(3*mainE - 30)
	cases := []struct {
		name   string
		mut    func(*view)
		margin uint64
		want   string // in the refusal; "" with note: a note
		note   bool
	}{
		{"mode presence", func(v *view) { v.jobs.JudgePayMode = jobstypes.JudgePayMode_JUDGE_PAY_MODE_PRESENCE }, mainMargin, "", true},
		{"no signer yet", func(v *view) { v.jobs.JudgeWeightsSigner = "" }, mainMargin, "", true},
		{"another signer", func(v *view) { v.jobs.JudgeWeightsSigner = "dendra1other" }, mainMargin, "not judge_weights_signer", false},
		{"reserve split", func(v *view) { v.emission.Model = emissiontypes.EmissionModel_EMISSION_MODEL_RESERVE_SPLIT }, mainMargin, "", true},
		{"epoch zero", func(v *view) { v.emission.EpochBlocks = 0 }, mainMargin, "epoch_blocks is 0", false},
		{"open juries", func(v *view) { v.jobs.SealedVerdicts = false }, mainMargin, "sealed_verdicts is off", false},
		{"a commit phase too short for any margin", func(v *view) { v.jobs.VerdictCommitBlocks = 3 }, mainMargin, "must be at least", false},
		{"margin too small", func(v *view) {}, 2, "must be at least", false},
		{"stalled node", func(v *view) { v.now = v.blockTime.Add(11 * time.Minute) }, mainMargin, "away from the local clock", false},
		{"head from the future", func(v *view) { v.now = v.blockTime.Add(-11 * time.Minute) }, mainMargin, "away from the local clock", false},
		{"forged head", func(v *view) {
			v.height = 1_000_000_000_000
			v.blockTime = v.now
			v.lastPeriod = 0
		}, mainMargin, "implausible", false},
		{"no earliest block", func(v *view) { v.earliestHeight = 0 }, mainMargin, "earliest block unread", false},
		{"last above the boundary", func(v *view) { v.lastPeriod = 4 * mainE }, mainMargin, "above the next boundary", false},
		{"thirty-one epochs ahead", func(v *view) { *v = mainView(40*mainE - 30); v.lastPeriod = 9 * mainE }, mainMargin, "more than 30 epochs", false},
	}
	for _, c := range cases {
		v := mainView(at)
		c.mut(&v)
		p := decide(v, c.margin)
		if p.act != actNone {
			t.Fatalf("%s: acts %v", c.name, p.act)
		}
		if c.note {
			if p.refusal != "" || p.note == "" {
				t.Fatalf("%s: %+v, want a note", c.name, p)
			}
			continue
		}
		if !strings.Contains(p.refusal, c.want) {
			t.Fatalf("%s: refusal %q, want %q", c.name, p.refusal, c.want)
		}
	}
	// Thirty epochs ahead is still posted: a service stopped a month comes back alone.
	v := mainView(40*mainE - 30)
	v.lastPeriod = 10 * mainE
	if p := decide(v, mainMargin); p.act != actList {
		t.Fatalf("thirty epochs: %+v", p)
	}
}

func TestNextBoundary(t *testing.T) {
	for _, c := range []struct {
		h    int64
		e, b uint64
	}{{1, 20, 20}, {19, 20, 20}, {20, 20, 40}, {17279, mainE, mainE}, {17280, mainE, 2 * mainE}} {
		if b, ok := nextBoundary(c.h, c.e); !ok || b != c.b {
			t.Fatalf("h %d e %d: %d %v", c.h, c.e, b, ok)
		}
	}
	for _, c := range []struct {
		h int64
		e uint64
	}{{0, 20}, {-5, 20}, {10, 0}, {math.MaxInt64, math.MaxUint64 - 1}} {
		if _, ok := nextBoundary(c.h, c.e); ok {
			t.Fatalf("h %d e %d accepted", c.h, c.e)
		}
	}
}

// The bounds at their edge: one block too many for the time elapsed, one period above the boundary.
func TestDecide_Edges(t *testing.T) {
	b := uint64(3 * mainE)
	at := int64(b) - mainMargin
	plausible := func(blocks int64) plan {
		v := mainView(at)
		v.earliestTime = v.blockTime.Add(-100 * time.Second)
		v.earliestHeight = at - blocks
		return decide(v, mainMargin)
	}
	if p := plausible(202); p.refusal != "" || p.act != actList {
		t.Fatalf("202 blocks in 100 s refused: %+v", p)
	}
	if p := plausible(203); !strings.Contains(p.refusal, "implausible") {
		t.Fatalf("203 blocks in 100 s accepted: %+v", p)
	}
	last := func(period uint64) plan {
		v := mainView(at)
		v.lastPeriod = period
		return decide(v, mainMargin)
	}
	if p := last(b); p.refusal != "" || p.act != actNone {
		t.Fatalf("the list of this boundary already posted: %+v", p)
	}
	if p := last(b + 1); !strings.Contains(p.refusal, "above the next boundary") {
		t.Fatalf("a last period one above the boundary: %+v", p)
	}
}

// A margin at or above the commit phase is lowered below it, and the list still goes.
func TestDecide_MarginFollowsTheCommitPhase(t *testing.T) {
	v := mainView(int64(3*mainE) - 100)
	p := decide(v, 120)
	if p.refusal != "" || p.act != actList || !strings.Contains(p.note, "lowered to 119") {
		t.Fatalf("%+v", p)
	}
	v = mainView(int64(3*mainE) - 120)
	if p := decide(v, 120); p.act == actList {
		t.Fatalf("posted 120 blocks ahead with a commit phase of 120: %+v", p)
	}
}
