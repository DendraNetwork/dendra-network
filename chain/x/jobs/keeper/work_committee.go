package keeper

import (
	"context"
	"errors"
	"strings"

	"cosmossdk.io/collections"
)

// anchorWorkCommittee writes the anchor once, at the first moment the committee is derivable.
//
// It is called from both places where the seed becomes available: `OpenJob` when there is no reveal
// delay, and the EndBlocker when a deferred reveal lands. A single caller would have left half the jobs
// unanchored, and that half is the live chain's (`committee_reveal_delay = 1`).
//
// It never rewrites: an anchor that can be rewritten is not an anchor.
//
// It anchors nothing when the derivation fails (reveal pending, unreadable pool or job), on purpose.
// Anchoring an impossible derivation would amount to inventing a committee, and no default is supplied
// on a criterion that decides who is paid.
//
// Epoch 16: a derivation that succeeds with no eligible miner is anchored empty (emptyWorkCommittee).
// The draw reads the live stake and the block time (stake.go::coversJob, ::drawWeight), so a job left
// on the derivation would follow the stakes: a miner that adds stake walks into its committee and leaves
// it again when it withdraws, after settlement has counted on it. Anchored empty, the job is served by
// nobody and expires with its fee refunded (job_expiry.go), as an empty draw did before epoch 16.
//
// It returns no error because it is called from an EndBlocker, where an error aborts the block for
// every validator. A failed anchoring leaves the job on the derivation, the previous behaviour:
// degraded, never broken.
func (k Keeper) anchorWorkCommittee(ctx context.Context, jobId string) {
	if raw, err := k.WorkCommittee.Get(ctx, jobId); err == nil && raw != "" {
		return
	}
	ordered, err := k.deriveCommitteeOrdered(ctx, jobId, k.workCommitteeSize(ctx))
	if err != nil {
		return
	}
	if len(ordered) == 0 {
		_ = k.WorkCommittee.Set(ctx, jobId, emptyWorkCommittee)
		return
	}
	_ = k.WorkCommittee.Set(ctx, jobId, strings.Join(ordered, ","))
}

// emptyWorkCommittee is the anchor of a draw that found no eligible miner. No miner id is "-".
const emptyWorkCommittee = "-"

// recordAnswerAnchor writes JobAnswerAnchor[jobId] = `anchor`, the last block before the first one in which
// CreateCommit accepts a commit of the job's work committee: the age MsgDeclareUnserved judges counts from
// the block after it (msg_server_declare_unserved.go::declarationAdmissible). Each path that lands the
// committee seed calls it with its own anchor:
//   - OpenJob without a reveal delay, in block h: the seed is set by the transaction, and the commits of the
//     later transactions of h are accepted, so the anchor is h-1 (answerAnchorBefore);
//   - the reveal pass of the end blocker, in block R: transactions run before it, so no commit of R is
//     accepted and the anchor is R itself;
//   - SubmitVrfBeacon on a pending reveal, in block t: like OpenJob, the anchor is t-1.
//
// No anchor is above the height that writes it, so an export always carries it as an age of 0 or more and
// an import at the export height restores it exactly (genesis.go).
//
// It never rewrites: an anchor already written stays, so the count cannot restart and a second landing path
// cannot move it. An anchor it cannot read is not rewritten either, and the error is returned: the caller
// decides, and a job left without an anchor is only refused the early declaration, its escrow returning at
// the expiry.
func (k Keeper) recordAnswerAnchor(ctx context.Context, jobId string, anchor uint64) error {
	_, err := k.JobAnswerAnchor.Get(ctx, jobId)
	if err == nil {
		return nil
	}
	if !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	return k.JobAnswerAnchor.Set(ctx, jobId, anchor)
}

// answerAnchorBefore is the anchor of a committee whose members can commit from block h on: h-1, and 0 for
// h <= 1. The clamp can only start the window later than h, never earlier.
func answerAnchorBefore(h int64) uint64 {
	if h <= 1 {
		return 0
	}
	return uint64(h - 1)
}
