package main

import (
	"fmt"
	"math"
	"time"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// When to post (README.md, "When it posts"). The decision is a pure function of what one pass read at one height, so
// a restart doubles nothing: everything is read again from the chain.

const (
	// maxClockSkew bounds the gap between the head block's time and the local clock: a node that stalled signs
	// nothing. A node that lies with care can still forge a head that passes (README.md, "The node is trusted").
	maxClockSkew = 10 * time.Minute
	// maxPeriodsAhead bounds a period against the last one posted. The chain refuses a period above the height plus
	// one epoch (x/jobs/keeper/msg_server_judge_weights.go::maxPostablePeriod, G155), so a period too high no
	// longer freezes the lists after it; the bound stays here so that a head a node forged signs nothing.
	maxPeriodsAhead = 30
	// minMargin keeps at least two heights in the posting window [B-margin, B-2].
	minMargin = 3
)

type action int

const (
	actNone action = iota
	actList
	actRoot
)

func (a action) String() string {
	switch a {
	case actList:
		return "list"
	case actRoot:
		return "trap_root"
	}
	return "none"
}

// view is what one pass read, every chain value at the same height.
type view struct {
	height         int64
	blockTime      time.Time
	earliestHeight int64
	earliestTime   time.Time
	now            time.Time
	jobs           jobstypes.Params
	emission       emissiontypes.Params
	signer         string // the address of the service's key
	lastPeriod     uint64 // JudgeWeightsPeriod, 0 when no list was ever posted
	rootPosted     bool   // a trap root exists for the boundary
}

// plan is the decision of one pass. A refusal means nothing may be signed and a human should read why; a note means
// there is nothing to do, which is normal.
type plan struct {
	boundary uint64
	epoch    uint64
	act      action
	refusal  string
	note     string
}

// nextBoundary is the first multiple of epochBlocks above height: the height whose BeginBlock pays the judges
// (x/emission/keeper/epoch.go::RunEpoch fires the presence epoch at h % epoch_blocks == 0). false on overflow, or
// above the last height a block can have.
func nextBoundary(height int64, epochBlocks uint64) (uint64, bool) {
	if height <= 0 || epochBlocks == 0 {
		return 0, false
	}
	h := uint64(height)
	b := (h/epochBlocks + 1) * epochBlocks
	if b <= h || b/epochBlocks != h/epochBlocks+1 || b > math.MaxInt64 {
		return 0, false
	}
	return b, true
}

func decide(v view, margin uint64) plan {
	if v.jobs.JudgePayMode != jobstypes.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED {
		return plan{note: "judge pay mode is not weighted: no list is read by the chain"}
	}
	if v.jobs.JudgeWeightsSigner == "" {
		return plan{note: "judge_weights_signer is empty: the chain refuses every list"}
	}
	if v.signer != "" && v.jobs.JudgeWeightsSigner != v.signer {
		return plan{refusal: "this key is not judge_weights_signer"}
	}
	if v.emission.Model != emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE {
		return plan{note: "emission model is not presence: no judge epoch runs"}
	}
	e := v.emission.EpochBlocks
	p := plan{epoch: e}
	if e == 0 {
		p.refusal = "epoch_blocks is 0"
		return p
	}
	// The snapshot argument (README.md, "When it posts"): a seat drawn after the snapshot has a whole commit phase
	// ahead of it, longer than the margin, so it cannot reveal before the boundary. It holds only on sealed juries.
	if !v.jobs.SealedVerdicts {
		p.refusal = "sealed_verdicts is off: a juror drawn after the snapshot could earn units before the boundary"
		return p
	}
	// A vote that shortens the commit phase below the margin lowers the margin with it, rather than leaving every
	// boundary without a list.
	if margin >= v.jobs.VerdictCommitBlocks && v.jobs.VerdictCommitBlocks > 0 {
		margin = v.jobs.VerdictCommitBlocks - 1
		p.note = fmt.Sprintf("margin lowered to %d, below verdict_commit_blocks", margin)
	}
	if margin < minMargin || margin >= v.jobs.VerdictCommitBlocks {
		p.refusal = fmt.Sprintf("margin %d must be at least %d and below verdict_commit_blocks (%d)", margin, minMargin, v.jobs.VerdictCommitBlocks)
		return p
	}
	if v.height <= 0 || v.blockTime.IsZero() || v.now.IsZero() {
		p.refusal = "head unread"
		return p
	}
	if skew := v.now.Sub(v.blockTime); skew > maxClockSkew || skew < -maxClockSkew {
		p.refusal = fmt.Sprintf("head block time is %s away from the local clock", skew.Round(time.Second))
		return p
	}
	// No block comes less than half a second after the one before: a head far above that is a forged answer.
	if v.earliestHeight <= 0 || v.earliestHeight > v.height || v.earliestTime.After(v.blockTime) {
		p.refusal = "earliest block unread"
		return p
	}
	if span := v.blockTime.Sub(v.earliestTime); uint64(v.height-v.earliestHeight) > 2*uint64(span/time.Second)+2 {
		p.refusal = fmt.Sprintf("head %d is implausible: %d blocks in %s", v.height, v.height-v.earliestHeight, span.Round(time.Second))
		return p
	}
	b, ok := nextBoundary(v.height, e)
	if !ok {
		p.refusal = "next boundary overflows"
		return p
	}
	p.boundary = b
	last := v.lastPeriod
	switch {
	case last > b:
		p.refusal = fmt.Sprintf("the last period posted (%d) is above the next boundary (%d): the chain refuses every list until it passes it", last, b)
		return p
	case last > 0 && e <= math.MaxUint64/maxPeriodsAhead && b-last > maxPeriodsAhead*e:
		p.refusal = fmt.Sprintf("the next boundary (%d) is more than %d epochs above the last period posted (%d): a human must read why", b, maxPeriodsAhead, last)
		return p
	}
	dist := b - uint64(v.height)
	if dist < 2 {
		// A transaction sent now enters at b at the earliest, after the epoch has run.
		p.note = "too close to the boundary"
		return p
	}
	if last < b && dist <= margin {
		p.act = actList
		return p
	}
	if !v.rootPosted {
		p.act = actRoot
		return p
	}
	if last == b {
		p.note = "the list of this boundary is posted"
	} else {
		p.note = "waiting for the posting window"
	}
	return p
}
