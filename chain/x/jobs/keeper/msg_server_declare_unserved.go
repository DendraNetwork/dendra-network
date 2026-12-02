package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// DeclareUnserved declares that nobody served a job before its expiry (G16). Anyone may send it: the chain
// decides from its own state, and the fee goes back to the job's client, never to the sender, so a sender
// gains nothing but the refund of a stranger. It refuses unless
//   - `job_early_expiry_blocks` is above 0 (0 keeps the declaration off: the escrow waits for the expiry);
//   - the job exists, holds a fee, and is exactly "open": any marker means a settlement, a verdict or a refund
//     already owns the money;
//   - its work committee has been able to answer for at least `job_early_expiry_blocks` blocks, counted from
//     the first block in which the chain accepts a commit of a member (the block after JobAnswerAnchor);
//   - its work committee is derivable and no member of it has committed. A commit from a miner the draw did
//     not assign is not service;
//   - no declaration of the job is already waiting for its judgement.
//
// The message moves nothing. It books the job in PendingDeclaration, and the end blocker of the same block
// judges it, after every transaction of the block (job_expiry.go::judgeDeclarations): a member's commit
// placed after the declaration in the same block is service, and nothing is refunded. Judging here, in the
// transaction, let a declaration ordered before the primary's answer take the fee away from work done in
// that very block. The refund is the expiry pass's own (job_expiry.go::refundUnservedJob, source "early").
//
// The age is read from JobAnswerAnchor, the last block before the first one in which a commit of a member
// is accepted, written once by the path that lands the job's committee seed
// (work_committee.go::recordAnswerAnchor):
//   - OpenJob without a reveal delay, in the opening block h: the seed is set there, and CreateCommit accepts
//     the commits of later transactions of that block, so the anchor is h-1;
//   - the reveal pass of the end blocker, at the reveal height R: CreateCommit refuses while the seed is
//     empty and transactions run before the end blocker, so the first accepted commit is in R+1 and the
//     anchor is R;
//   - SubmitVrfBeacon, in block t, when it lands the seed of a pending reveal: commits of later transactions
//     of t are accepted, so the anchor is t-1;
//   - InitGenesis, from the exported age, re-anchored at the import height (genesis.go).
//
// A late or deferred reveal therefore moves the start of the count with it: every member has
// `job_early_expiry_blocks` blocks in which its commit is accepted before anyone may declare the job. A job
// without an anchor (committee not revealed yet, or opened before the anchor was recorded) is not judged:
// an unknown age is not an old one, and the expiry returns its escrow.
func (k msgServer) DeclareUnserved(ctx context.Context, msg *types.MsgDeclareUnserved) (*types.MsgDeclareUnservedResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	if err := k.declarationAdmissible(ctx, msg.JobId, h); err != nil {
		return nil, err
	}
	pending, err := k.PendingDeclaration.Has(ctx, msg.JobId)
	if err != nil {
		return nil, errorsmod.Wrapf(sdkerrors.ErrLogic, "job %q pending declarations unreadable: %s", msg.JobId, err.Error())
	}
	if pending {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"job %q is already declared unserved: the declaration is judged at the end of the block", msg.JobId)
	}
	if err := k.PendingDeclaration.Set(ctx, msg.JobId); err != nil {
		return nil, errorsmod.Wrapf(sdkerrors.ErrLogic, "job %q declaration could not be booked: %s", msg.JobId, err.Error())
	}
	sdk.UnwrapSDKContext(ctx).Logger().Info("DeclareUnserved: declaration booked, judged at the end of the block",
		"job_id", msg.JobId, "sender", msg.Creator, "height", h)
	return &types.MsgDeclareUnservedResponse{JudgedAtHeight: h}, nil
}

// declarationAdmissible is the judgement of a declaration of job `jobId` at height `h`, every criterion of
// DeclareUnserved but the pending one. The message runs it to refuse early, and the end blocker runs it again
// after every transaction of the block, before it refunds (job_expiry.go::judgeDeclaration). A criterion it
// cannot read is a refusal, never a default.
func (k Keeper) declarationAdmissible(ctx context.Context, jobId string, h int64) error {
	params, err := k.Params.Get(ctx)
	if err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "module parameters unreadable: %s", err.Error())
	}
	early := params.JobEarlyExpiryBlocks
	if early == 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"job_early_expiry_blocks = 0: the early declaration is off, the escrow waits for the expiry")
	}

	job, err := k.Job.Get(ctx, jobId)
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(sdkerrors.ErrKeyNotFound, "job %q does not exist", jobId)
	}
	if err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "job %q unreadable: %s", jobId, err.Error())
	}
	if job.Fee == 0 {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "job %q holds no escrow (fee 0)", jobId)
	}
	if job.State != "open" {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"job %q is not open (state %q): a settlement, a verdict or a refund already owns its escrow", jobId, job.State)
	}

	// The age, from the first block a member can commit, anchor+1. Compared without adding to the anchor,
	// so an anchor near the top of uint64 refuses instead of wrapping around.
	anchor, err := k.JobAnswerAnchor.Get(ctx, jobId)
	if errors.Is(err, collections.ErrNotFound) {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"job %q has no answer anchor (committee not revealed yet): its age cannot be judged", jobId)
	}
	if err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "job %q answer anchor unreadable: %s", jobId, err.Error())
	}
	if h <= 0 || uint64(h) <= anchor || uint64(h)-anchor-1 < early {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"job %q too young: it may be declared unserved %d blocks after the first block its committee can answer in (anchor %d, now %d)",
			jobId, early, anchor, h)
	}

	// Served? The criterion of the expiry pass, on the same committee: the anchored draw, else the
	// derivation (committee.go::assignedCommitteeOrdered), at the governed size the params above give.
	members, err := k.assignedCommittee(ctx, jobId, effectiveWorkCommitteeSize(params))
	if err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"job %q work committee not derivable (deferred reveal pending, or the pool unreadable): %s", jobId, err.Error())
	}
	served, err := k.memberCommitted(ctx, jobId, members)
	if err != nil {
		return errorsmod.Wrapf(sdkerrors.ErrLogic, "job %q commit store unreadable: %s", jobId, err.Error())
	}
	if served {
		// The early declaration judges only "nobody of the committee answered". Whether an answer can still
		// be paid (an incomplete committee, another seat than the primary) is the expiry pass's judgement,
		// at its appointment (job_expiry.go::canStillSettle).
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"job %q was served by a member of its work committee: its escrow waits for the settlement or the expiry", jobId)
	}
	return nil
}
