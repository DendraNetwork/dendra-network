package reveal

import (
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The window of a reveal (G127). A juror can only use the primary's reveal while it may still vote, and the
// chain dates that from the jury's seating height (`query jobs audit-committee`, anchored_height, written
// beside the seats by x/jobs/keeper/miner_vitality.go::anchorCommittee) and from its params:
//
//   - a sealed jury (x/jobs/keeper/audit_round.go): a juror seals while anchored < h <= commit_end, with
//     commit_end = anchored + verdict_commit_blocks for round 1. A replacement round opens when that phase
//     closes, at h = commit_end exactly (audit_round.go::closeCommitPhase, `h > at` opens nothing), for
//     verdict_commit_blocks more, up to audit_max_rounds rounds. Round r therefore ends at
//     anchored + r x verdict_commit_blocks, and no juror seals after anchored + audit_max_rounds x
//     verdict_commit_blocks;
//   - a jury in the open (epoch 15 rules): its verdicts are tallied at anchored + audit_resolve_timeout, and a
//     tally below the bar defers without bound (audit_sampling.go::resolveDisputedAudit), so a late reveal
//     still counts until the job is resolved: the job leaving the disputed set is the end, and the first tally
//     is the deadline the alerts read.
//
// No duration is written here: the end is a height, read on the chain. The rules are read once per jury, at
// the worker's first sight of it, and kept with it (Worker.dateWindow), since the chain copies the params in
// force at the seating into the jury (audit_round.go::openSealedRound). The round itself is not queryable, so a
// vote that changes the params between a seating and that first sight dates the jury with the new ones: a
// residual limit. Last is also an upper bound: when no replacement round opens,
// the real end is the first commit end, and a deposit between the two reaches a juror that can no longer seal.

// Rules are the params that date a jury's window.
type Rules struct {
	Sealed         bool
	CommitBlocks   uint64
	MaxRounds      uint64
	ResolveTimeout uint64
}

// ReadRules reads the params, or says why they were not read. An omitted field is the proto3 zero; a field of
// the wrong shape, or a sealed jury without a phase or a round, is not a value (the chain's Validate refuses
// both, x/jobs/types/params.go).
func ReadRules(c *chaincli.Chain) (*Rules, string) {
	d, err := c.Query("params")
	if err != nil {
		return nil, clip("the params were not read: "+err.Error(), 200)
	}
	p := wire.Obj(d["params"])
	if p == nil {
		return nil, "the answer of `query jobs params` has no params object"
	}
	r := &Rules{}
	switch v := p["sealed_verdicts"].(type) {
	case nil:
	case bool:
		r.Sealed = v
	default:
		return nil, "sealed_verdicts is not a boolean"
	}
	for _, f := range []struct {
		name string
		to   *uint64
	}{{"verdict_commit_blocks", &r.CommitBlocks}, {"audit_max_rounds", &r.MaxRounds}, {"audit_resolve_timeout", &r.ResolveTimeout}} {
		n, ok := wire.ZeroUint(p, f.name)
		if !ok {
			return nil, f.name + " is not an unsigned integer"
		}
		*f.to = n
	}
	if r.Sealed && (r.CommitBlocks == 0 || r.MaxRounds == 0 || r.CommitBlocks > 1<<32 || r.MaxRounds > 1<<8) {
		return nil, fmt.Sprintf("sealed juries with verdict_commit_blocks=%d and audit_max_rounds=%d: not params the chain accepts",
			r.CommitBlocks, r.MaxRounds)
	}
	if r.ResolveTimeout > 1<<40 {
		return nil, "audit_resolve_timeout out of range"
	}
	return r, ""
}

// Window is one jury's window, in block heights.
type Window struct {
	Anchored uint64 `json:"anchored"`
	Sealed   bool   `json:"sealed"`
	// Span is one commit phase for a sealed jury, the audit timeout for a jury in the open (0: no deadline).
	Span uint64 `json:"span"`
	// Last is the end of the last commit phase a sealed jury can open; 0 for a jury in the open.
	Last uint64 `json:"last,omitempty"`
}

// WindowOf is the window of a jury seated at anchored, or false when it cannot be known: rules unread, or an
// anchor without its seating height (old state, which the query answers as 0).
func WindowOf(r *Rules, anchored uint64) (Window, bool) {
	if r == nil || anchored == 0 {
		return Window{}, false
	}
	if r.Sealed {
		return Window{Anchored: anchored, Sealed: true, Span: r.CommitBlocks, Last: anchored + r.MaxRounds*r.CommitBlocks}, true
	}
	return Window{Anchored: anchored, Span: r.ResolveTimeout}, true
}

// Target is the end of the phase a reveal made at h must beat (0: none): for a sealed jury the commit end of
// the round h falls in, for a jury in the open its first tally.
func (w Window) Target(h uint64) uint64 {
	if w.Span == 0 {
		return 0
	}
	if !w.Sealed {
		return w.Anchored + w.Span
	}
	r := uint64(1)
	if h > w.Anchored {
		r = (h - w.Anchored + w.Span - 1) / w.Span
	}
	return min(w.Anchored+r*w.Span, w.Last)
}

// Open says whether a deposit made at h can still be used. A sealed juror seals up to the last commit end
// included; a deposit is made only while at least that block is ahead (h < Last). A jury in the open is
// closed by the job leaving the disputed set, which the worker reads on its own.
func (w Window) Open(h uint64) bool { return !w.Sealed || h < w.Last }

// The phases of a reveal, as the status names them.
const (
	PhaseRevealed = "revealed" // every keyed juror of the last jury read holds its deposit
	PhaseOnTime   = "on-time"  // not delivered yet, in the first half of its phase
	PhaseLate     = "late"     // not delivered at half of its phase, or past the first tally of a jury in the open
	PhaseClosing  = "closing"  // not delivered, a quarter of the phase or less left
	PhaseClosed   = "closed"   // the window ended: nothing more is deposited
	PhaseWaiting  = "waiting"  // no jury to seal to yet, or the window is not known
)

// Phase is the phase at h of a reveal not delivered yet. The thresholds are fractions of the phase, never a
// duration.
func (w Window) Phase(h uint64) string {
	if !w.Open(h) {
		return PhaseClosed
	}
	t := w.Target(h)
	if t == 0 {
		return PhaseOnTime
	}
	if h >= t && !w.Sealed {
		return PhaseLate
	}
	start := w.Anchored
	if w.Sealed && t > w.Span {
		start = t - w.Span
	}
	left := uint64(0)
	if t > h {
		left = t - h
	}
	switch {
	case left*4 <= w.Span:
		return PhaseClosing
	case h > start && (h-start)*2 >= w.Span:
		return PhaseLate
	}
	return PhaseOnTime
}

// capDelay bounds a back-off of d seconds so that a last attempt always comes before the deadline: at most half
// the time left (remaining blocks at the block time this worker measured), and at most the poll while no block
// time is measured. A job without a deadline keeps its back-off.
func capDelay(d float64, remaining uint64, deadline bool, blockSecs, poll float64) float64 {
	if !deadline {
		return d
	}
	if blockSecs <= 0 {
		return min(d, max(poll, 0.5))
	}
	return min(d, float64(remaining)*blockSecs/2)
}
