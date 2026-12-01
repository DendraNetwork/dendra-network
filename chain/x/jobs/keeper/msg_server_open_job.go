package keeper

import (
	"context"
	"fmt"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// OpenJob escrows the fee and fixes the job's beacon. The client deposits `fee` into the "jobs"
// module account, so payment can no longer be withdrawn once miners start working, and the chain
// fixes an unpredictable beacon (block height and block time, both decided by consensus) for this
// job. The assigned committee derives from that beacon: the creator cannot shop for a jobId that
// yields a friendly committee.
func (k msgServer) OpenJob(ctx context.Context, msg *types.MsgOpenJob) (*types.MsgOpenJobResponse, error) {
	clientBz, err := k.addressCodec.StringToBytes(msg.Creator)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}
	// "__" separates the two halves of a Commit key (jobId__minerId), so it is forbidden inside a
	// jobId: otherwise extracting the minerId by LastIndex splits at the wrong place and a vote or a
	// slash gets attributed to the wrong miner.
	if msg.JobId == "" || strings.Contains(msg.JobId, "__") {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "invalid jobId (must be non-empty and contain no '__')")
	}
	// G18: an id the deletion pass deleted is never opened again (job_prune.go). A leftover appointment of the
	// deleted job (an expiry, an audit deadline) would otherwise act on the new one. Checked before the escrow
	// moves; a tombstone that cannot be read refuses.
	if dead, err := k.JobTombstone.Has(ctx, msg.JobId); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "deleted-job registry unreadable: the id cannot be checked (fail-closed refusal)")
	} else if dead {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"job %q was deleted after it finished: its id can never be opened again", msg.JobId)
	}

	// Params are read once and reused by the Nash guard and by the reveal delay below.
	//
	// Fail closed, since both consumers depend on it. Treating a failed read as a working mode skipped
	// the Nash guard, so an arbitrarily large fee passed in optimistic mode, and made
	// `committee_reveal_delay` fall back to 0, the predictable seed the deferred reveal exists to
	// remove. Two anti-grinding guards were disarmed by the same absence without a single error. A
	// params read that fails authorises nothing.
	params, perr := k.Params.Get(ctx)
	if perr != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic,
			"module parameters unreadable: neither the Nash guard nor the reveal delay can be evaluated (fail-closed refusal)")
	}
	// Nash guard, optimistic mode only. Cheating must stay -EV: with an audit rate
	// s = audit_sample_bps and a slash P = slash_leak_bps * stake, the Nash inequality s*P > (1-s)*g
	// (with g approximately the fee) requires
	//     audit_sample_bps * slash_leak_bps * stake > (10000-audit_sample_bps) * 10000 * fee.
	// Since epoch 16 it holds per miner, not on min_stake: some miner the draw could take must carry it with
	// its own stake. Since R171 it holds over all the jobs that miner has open, this one included, since one
	// stake answers for every job it could cheat at once (stake.go::nashCovered, ::coversJob, ::nashMinStake,
	// where big.Int keeps the products overflow-free). The draw then keeps only the miners that carry it
	// (committee.go). Fail-safe: an armed optimistic mode with no audit at all (sample 0) or no slash asks
	// for more stake than exists, and every job is refused. Dormant in redundant mode (the default), where
	// peer comparison carries verification.
	// The models of the job, decided before the guard and before the escrow is taken, at the pool anchor
	// computed below by the same function of the same height (`job_models.go::jobModelsAt`). The guard
	// reads the draw's candidacy, which keeps only the miners serving these models.
	models, merr := k.jobModelsAt(ctx, params, msg.ModelId, msg.Fee, frozenPoolAnchor(sdk.UnwrapSDKContext(ctx).BlockHeight()))
	if merr != nil {
		return nil, merr
	}
	if params.VerificationMode == 1 && !k.nashCovered(ctx, params, msg.Fee, models) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"fee too high for the optimistic Nash equilibrium: no miner that could be drawn stakes enough over its open jobs, lower the fee")
	}

	coins := sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(msg.Fee)))
	if err := k.bankKeeper.SendCoinsFromAccountToModule(ctx, sdk.AccAddress(clientBz), types.ModuleName, coins); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInsufficientFunds, err.Error())
	}

	// Anti-grinding beacon. The committee derives from the beacon, so the creator must not be able to
	// pick a jobId that yields a friendly committee. Two regimes, selected by committee_reveal_delay:
	//   - delay == 0: the seed is fixed at open time from `height:time`. Both quantities are visible
	//     to the job creator, so the seed is predictable. Devnet only.
	//   - delay  > 0: deferred reveal. The seed stays empty; the EndBlocker fixes it at H+delay from
	//     the AppHash of that future block, unknown when the job is opened, so grinding the jobId
	//     buys nothing. Commits are refused until the seed is revealed (see CreateCommit and
	//     assignedCommittee).
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	delay := params.CommitteeRevealDelay
	if delay == 0 {
		seed := k.committeeBaseSeed(ctx, fmt.Sprintf("%d:%d", sdkCtx.BlockHeight(), sdkCtx.BlockTime().UnixNano()))
		if err := k.Beacon.Set(ctx, msg.JobId, types.Beacon{JobId: msg.JobId, Seed: seed}); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
	} else {
		if err := k.Beacon.Set(ctx, msg.JobId, types.Beacon{JobId: msg.JobId, Seed: ""}); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
		revealH := sdkCtx.BlockHeight() + int64(delay)
		if err := k.PendingReveal.Set(ctx, collections.Join(revealH, msg.JobId)); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
	}

	// The juror pool freeze is anchored here and nowhere else. By construction the anchor
	// predates every seed, whatever the seed's source (decentralised VRF, AppHash fallback, or any
	// future scheme), which makes it safe without proving freshness again at each draw. An anchor
	// taken later, at each draw, would admit more jurors and would be wrong under the fallback
	// regime, where the seed is derivable one block ahead.
	// The accepted price: a job's eligible pool shrinks as the job ages, which is why
	// Validate() enforces `miner_prune_blocks >= dispute_window`.
	// A job opened into an empty pool is born unverifiable, and nothing ever repairs it.
	// The freeze below is permanent by design: whoever is not eligible at this height never
	// becomes eligible for this job. The audit jury is drawn from that same frozen pool minus the
	// primary, so a job opened while fewer than `audit_min_quorum + 1` miners are eligible can never
	// reach a quorum, at any later date, by any transaction. On a chain where this happened it was
	// 42 jobs out of 51, and 272 406 udndr that no path could release.
	//
	// It takes no attacker and no bug: a job opened while zero miners are registered, as an
	// operator's own end-to-end check can do while bringing a network up, reproduces it.
	//
	// Refusing is the only honest answer. Accepting and hoping miners arrive is what the frozen pool
	// makes impossible, and the refusal is legible: the client sees why, at the moment it can still
	// act, instead of waiting forever on a job that looks open.
	//
	// The pool is frozen on the block before this one.
	// Freezing at the opening height itself ties with a `create-miner` landing in the same block, and
	// `minerInFrozenPool` is `reg <= freeze`, so a tie is enough to be in. The block is composed by a
	// proposer that can read this message from the mempool, so "registered in the same block" is its
	// choice, not a fact about who was already serving the network. See `frozenPoolAnchor`.
	// The cost is one block of latency for a miner that registers and a client that opens together,
	// paid by a fresh miner, never by one already running.
	//
	// One anchor, computed once, serves both the guard and the freeze. Certifying one population and
	// freezing another is how this guard came to accept a job whose pool was one miner short: the two
	// call sites must be given the same value.
	anchor := frozenPoolAnchor(sdkCtx.BlockHeight())
	if err := k.enoughEligibleMinersToVerify(ctx, msg.JobId, anchor, models); err != nil {
		return nil, err
	}
	if err := k.JobPoolFreezeHeight.Set(ctx, msg.JobId, anchor); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}

	// One escrow per job id, because a second one could never come back.
	// Nothing refused a re-open: `Job.Set` below simply overwrites the record, so a client retrying
	// "dup" with a different fee moved a second escrow into the module while the stored `job.Fee` kept
	// only the last one. Every exit (settlement, payout, the expiry refund) computes from `job.Fee`,
	// so the first escrow had no path out of the module at all, unreachable forever. An ordinary
	// application retry is enough to trigger it.
	// A job store that cannot be read refuses: it cannot say the id is free (G18).
	has, hErr := k.Job.Has(ctx, msg.JobId)
	if hErr != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "job store unreadable: the id cannot be checked (fail-closed refusal)")
	}
	if has {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"job %q already exists: re-opening it would take a second escrow that no settlement path could ever return", msg.JobId)
	}

	// The escrow gets a way out, set when it is taken.
	// The fee has just moved from the client to the module. Every other exit from that module account
	// runs through settlement, and settlement needs a primary that commits: a miner that never answers
	// therefore left the client's coins there forever, with no timeout, no message and no authority
	// path. The appointment below is the only thing that brings them back.
	// It is cancelled as soon as the job stops being untouched (abci.go checks the state and the commit
	// before refunding), so a served job is never clawed back by it.
	// No appointment without an escrow: `expireUnservedJob` returns immediately when `job.Fee == 0`,
	// so booking one for a fee-less job writes an entry that can never do anything. That matters
	// because this chain runs with no per-block gas limit (`max_gas = -1`) and with
	// `--minimum-gas-prices 0udndr`, so an `OpenJob` at Fee=0 is free, and without this guard filling
	// the collection would cost nothing.
	if msg.Fee > 0 {
		// `job_expiry_blocks`, 0 selecting the compiled 100 000. It is read from the params
		// this handler already holds, so the appointment and the guards above see one parameter set.
		if err := k.PendingJobExpiry.Set(ctx, collections.Join(sdkCtx.BlockHeight()+effectiveJobExpiry(params), msg.JobId)); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
	}

	// Sponsored (chat-gratuit-s1): the payer declares it gives the question away; the job then earns its miner no
	// demand right (settleOptimistic). Only the payer sets it, and it can only take a right away.
	job := types.Job{JobId: msg.JobId, Client: msg.Creator, MinerId: "", Fee: msg.Fee, State: "open", Sponsored: msg.Sponsored}
	models.apply(&job)
	if err := k.Job.Set(ctx, job.JobId, job); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	// The work committee anchor, placed here because of a measurement.
	// Written higher up, right after the seed, it anchored nothing: the derivation reads the pool
	// freeze height, which is only stored further down. The failure was silent, because the read
	// falls back to the derivation (green verdict, no anchor); the end-to-end test surfaced it.
	// Nothing is anchored when the reveal is deferred: the seed does not exist yet, and the EndBlocker
	// anchors when it arrives.
	if delay == 0 {
		k.anchorWorkCommittee(ctx, msg.JobId)
		// G16: the seed is set in this block, so CreateCommit accepts the commits of the later
		// transactions of this very block: the committee can answer from this height on, and the anchor
		// is the block before (work_committee.go::recordAnswerAnchor). A deferred reveal records its own
		// when it lands (abci.go).
		if err := k.recordAnswerAnchor(ctx, msg.JobId, answerAnchorBefore(sdkCtx.BlockHeight())); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
	}
	return &types.MsgOpenJobResponse{}, nil
}
