package keeper

import (
	"context"
	"strconv"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

// AdjudicateDispute closes a dispute permissionlessly, in place of the interim authority of
// ResolveDispute. Governance is not needed: the chain counts the votes of the juries it drew and
// decides on its own.
//
// Mechanism (G154: votes only, the chain computes no cosine):
//   - After the `dispute_window`, the audit jury and, when it falls short, a fresh redo jury drawn outside the
//     original committee have judged the optimistic primary's answer off-chain and voted on it, sealed
//     (MsgSealVerdict, MsgRevealVerdict) or in the open (`<jobId>__verdict__<minerId>` for the audit jury,
//     `<jobId>__redo__verdict__<minerId>` for the redo jury). One tally reads every jury
//     (antievasion.go::juryTally): only anchored seats, registered miners, outside the original committee and
//     the authors of the contested commits, weighted by the stake fixed at the seating.
//   - The audit jury decides when it reached the participation floor; the redo jury otherwise. Below the floor
//     on both, nothing concludes here and the dispute's deadline decides.
//   - The decision is the audit's: a hard slash at the relative bar of invalid votes, a vindication at the
//     relative bar of valid ones, neither otherwise (refused, the deadline decides). A slash upholds the
//     dispute: the disputer is refunded and rewarded; otherwise its bond goes to the Treasury (anti-grief).
//   - Only an optimistic primary is judged here. A job of the retired redundant settlement is left to its
//     deadline or to ResolveDispute.
//
// Trust moves from "honest majority of the committee" to "at least one honest bonded party plus a
// non-colluding fresh jury"; if the fresh jury colludes too, only the majority assumption
// remains (at scale, two independent colluding juries are far harder to obtain). Dormant by default
// (`dispute_window=0`).
func (k msgServer) AdjudicateDispute(ctx context.Context, msg *types.MsgAdjudicateDispute) (*types.MsgAdjudicateDisputeResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}
	p, err := k.Params.Get(ctx)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	job, err := k.Job.Get(ctx, msg.JobId)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "unknown job")
	}
	if !jobIsDisputed(job.State) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "no open dispute for this job")
	}
	if jobIsResolved(job.State) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "dispute already resolved (anti-replay)")
	}
	// G8: no vote of a revoked judge decides; the deadline rejudges or closes it (audit_judge_revoked.go).
	if k.auditUnjudgeable(ctx, p, job) {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"judge model %q of this job is revoked: no jury of it decides its audit, which its deadline judges again by the judge in force or closes as never audited", job.JudgeModelId)
	}
	// Re-commit window: gives the fresh committee time to re-submit its results off-chain.
	if p.DisputeWindow > 0 && sdk.UnwrapSDKContext(ctx).BlockHeight() < job.DisputeHeight+int64(p.DisputeWindow) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "re-adjudication window has not elapsed")
	}
	// Epoch 16: a sealed audit jury concludes once its outcome can no longer change, after the commit
	// phase when every seal is opened, otherwise after the reveal phase (audit_round.go). Before
	// that, a partial reveal is not a verdict: votes still sealed could reverse it. A transaction in
	// the last block of the reveal phase is not final either, since reveals may follow it in the block.
	if final, _, sealed, fErr := k.sealedJuryFinal(ctx, msg.JobId, sdk.UnwrapSDKContext(ctx).BlockHeight(), false); fErr != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, fErr.Error())
	} else if sealed && !final {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the sealed audit jury is still voting: seals unopened or reveal phase not over")
	}
	// The same rule for a sealed re-adjudication jury.
	redoKey := redoAnchorKey(msg.JobId)
	redoFinal, _, redoSealed, rfErr := k.sealedJuryFinal(ctx, redoKey, sdk.UnwrapSDKContext(ctx).BlockHeight(), false)
	if rfErr != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, rfErr.Error())
	}
	if redoSealed && !redoFinal {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the sealed re-adjudication jury is still voting: seals unopened or reveal phase not over")
	}
	// A jury votes on the answer of an optimistic primary. The restitution of a miner slashed by the retired
	// redundant committee compared embeddings, which the chain no longer holds (G154): that case, sealed or
	// in the open, is left to the dispute's deadline or to ResolveDispute.
	if !(jobIsOptimistic(job.State) && job.MinerId != "") {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "a re-adjudication jury judges an optimistic primary only; the dispute's deadline decides")
	}

	// The original committee (derivable from the beacon) is excluded from the fresh tally.
	orig, err := k.assignedCommittee(ctx, msg.JobId, effectiveWorkCommitteeSize(p))
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}

	// The voting set of the fresh committee must be anchored, like the verdict tally.
	// Otherwise any registered miner outside the original committee could vote: three identities at
	// `min_stake` would hold 100% of the redo stake, enough to get an honest miner slashed. No anchor means
	// fail closed; the audit timeout is the way out.
	//
	// `authors` holds the authors of the contested commits, which differ from the drawn set. Anchoring
	// already refuses them a seat; this second read catches the one case anchoring cannot see: a juror
	// already anchored that afterwards writes its own commit on the disputed job, which nothing forbids.
	authors, aErr := k.commitAuthorsOf(ctx, msg.JobId)
	if aErr != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, aErr.Error())
	}

	allowedRedo, redoAnchored := k.redoCommitteeAllowed(ctx, msg.JobId)

	// Verdicts of the audit jury (LLM-as-judge). A participation floor is required (>= effectiveSlashFloor(p)
	// distinct voters, stake-weighted): a slash is never pronounced below that floor (against false positives,
	// cross-GPU non-determinism and sybils).
	verdictCheated, verdictValid, verdictVoters, verdictInvalid, verdictSeats, verdictDistinctOps, verdictMaxOp := k.auditVerdictTally(ctx, msg.JobId, job.MinerId)
	verdictCanSlash := verdictVoters >= effectiveSlashFloor(p) // effective participation floor (governed when audit_min_quorum>0, else the v1 fallback) for a hard slash
	// The redo jury, sealed (epoch 16, G27) or in the open (G154), is tallied like the audit jury, over the
	// seats it may count: the drawn seats less the original committee and the contested authors. A seat whose
	// holder may not vote is not a seat, so excluded seats leave both sides of the relative bar at once. The
	// audit jury keeps precedence when it reached the floor. No anchored redo jury, no redo vote (fail closed).
	if !verdictCanSlash && redoAnchored {
		seatsRedo := make(map[string]bool, len(allowedRedo))
		for mid := range allowedRedo {
			if !orig[mid] && !authors[mid] {
				seatsRedo[mid] = true
			}
		}
		verdictCheated, verdictValid, verdictVoters, verdictInvalid, verdictSeats, verdictDistinctOps, verdictMaxOp = k.juryTally(ctx, msg.JobId, redoKey, job.MinerId, seatsRedo)
		verdictCanSlash = verdictVoters >= effectiveSlashFloor(p)
	}
	// Below the floor on both juries the adjudication does not conclude here: the audit timeout decides.
	if !verdictCanSlash {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "juries below the participation floor (audit and redo votes < floor) -> the audit timeout will decide")
	}

	// Participation is measured on success too, otherwise the sample is censored.
	//
	// The timeout emits `redo_participation` only for disputes that did not reach quorum, by definition
	// of a timeout. Measuring there alone observes only the left tail: every measurement would show
	// `responders < quorum` because that is the sample being collected, and calibration would be done on
	// censored data. Here the gate has been cleared and the adjudication is going to commit, so the event
	// survives (no rollback). The two emission points together give the full distribution, and
	// `resolved_by` separates the two populations at analysis time. `responders` is the number of votes the
	// deciding jury counted (G154: votes, not re-commits).
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent(
		"redo_participation",
		sdk.NewAttribute("job_id", msg.JobId),
		sdk.NewAttribute("seats", strconv.Itoa(len(allowedRedo))),
		sdk.NewAttribute("responders", strconv.Itoa(verdictVoters)),
		sdk.NewAttribute("resolved_by", "adjudication"),
	))

	pools, perr := k.Pools.Get(ctx)
	if perr != nil {
		pools = types.Pools{}
	}

	// Optimistic audit resolution. The k=1 settlement paid a primary without slashing it (no
	// SlashRecord). If that optimistic job is challenged (VRF audit M3, or a human dispute), the jury's votes
	// decide. A conviction means the primary was paid for a false result: hard slash (SlashLeakBps) +
	// SlashRecord + valid dispute. A vindication means nothing moves. This is what makes cheating -EV (Nash).
	// Fee-hold v2: the optimistic verdict is remembered so that the retention is consumed at the end of the
	// resolution; otherwise HeldFee/HeldBurn would stay frozen on this permissionless path.
	//
	// The decision rule in one sentence: slash if and only if participation >= the effective floor,
	// "invalid" >= ceil(2/3 of the anchored seats), and a stake majority is invalid. The bar is
	// relative to the anchored seats. Detail and cost: `auditRelativeBar`.
	cheated := auditSlashDecision(p, verdictCheated, verdictVoters, verdictInvalid, verdictSeats)
	// The vindication bar is the twin of the slash bar and just as relative. With neither slash nor
	// vindication at the relative bar, the adjudication does not conclude (error, no funds move, the audit
	// stays open, the timeout decides). A permissionless tx that refuses is the equivalent of the EndBlocker
	// deferring.
	if !cheated && !auditVindicateDecision(p, verdictValid, verdictVoters, verdictVoters-verdictInvalid, verdictSeats) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest,
			"verdicts below the relative bar (neither slash nor vindication at 2/3 of the anchored seats) -> the adjudication does not conclude; the audit timeout will defer")
	}
	optimisticCheated := cheated
	// `upheld` follows the verdict, not the survival of the miner. The primary may be absent: a
	// miner that exited or was pruned before the exit guard existed can outlive its job. Two decisions, one
	// basis each: the bond follows what the jury said, the slash follows what is left to slash.
	upheld := cheated
	if cheated {
		if m, me := k.Miner.Get(ctx, job.MinerId); me == nil {
			if err := k.slashMiner(ctx, &m, minerSlash{
				bps: p.SlashLeakBps, key: m.MinerId, pools: &pools,
				job: &job, record: true, recordID: job.MinerId, refundFee: true, cheat: true,
			}); err != nil {
				return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
			}
		} else {
			// Nothing left to slash, but a vanished primary's held pay is still queued under its id, and
			// the cheat is proven all the same (G120).
			if _, err := k.forfeitHeldPay(ctx, job.MinerId, job.JobId, &pools, false); err != nil {
				return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
			}
			// As antievasion.go::slashCheatedPrimary does for a vanished primary: the id derives from
			// the creator, so a new registration must not bring the welcome back (G125).
			if err := k.revokeWelcome(ctx, job.MinerId, job.JobId); err != nil {
				return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
			}
		}
	}

	if upheld {
		// Valid dispute: refund the bond and reward the disputer (whistleblower), bounded by the remaining Treasury.
		bond := job.DisputeBond
		reward := bond
		if reward > pools.Treasury {
			reward = pools.Treasury
		}
		if payout := bond + reward; payout > 0 {
			if dBz, de := k.addressCodec.StringToBytes(job.Disputer); de == nil {
				coins := sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(payout)))
				if err := k.bankKeeper.SendCoinsFromModuleToAccount(ctx, types.ModuleName, sdk.AccAddress(dBz), coins); err != nil {
					return nil, errorsmod.Wrap(sdkerrors.ErrInsufficientFunds, err.Error())
				}
			}
		}
		pools.Treasury -= reward
	} else {
		// Dispute rejected by the fresh committee: bond to the Treasury (anti-grief; the coins stay in the module).
		pools.Treasury += job.DisputeBond
	}
	// The bond is disposed of in both branches (returned or confiscated), so it is cleared on the job, as
	// the timeout path does ("consumed, not replayable"). The real anti-replay is the `+resolved` guard at
	// the top; a non-zero field that survives its own disposal would misreport the state.
	job.DisputeBond = 0
	if err := k.Pools.Set(ctx, pools); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	// Fee-hold v2: consume the retention on this permissionless path too, otherwise HeldFee/HeldBurn stay
	// frozen after `+resolved`. Confirmed cheater: the client is refunded from the retention
	// (held+cut+burn) and Demand is reversed (as in slashCheatedPrimary). Vindicated primary: the
	// retention is released to the miner and the burn happens at finality (as in the timeout). No-op when
	// nothing is retained (hold_bps=0).
	if optimisticCheated {
		if m, me := k.Miner.Get(ctx, job.MinerId); me == nil {
			k.refundRetainedToClient(ctx, &job, p, &m)
			if err := k.Miner.Set(ctx, m.MinerId, m); err != nil {
				return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
			}
		} else {
			// Primary vanished: refunding the client does not depend on the miner's survival
			// (nil = no Demand to reverse). Skipping the whole block left the retention frozen on
			// a `+resolved+adjudicated` job, an orphan debt.
			k.refundRetainedToClient(ctx, &job, p, nil)
		}
	} else {
		k.releaseHeld(ctx, &job) // nil-safe: miner gone, so the debt is kept and stays replayable
	}
	// `+adjudicated`. This path used to mark a bare `+resolved`, so an adjudicated audit
	// could not be told apart from a legacy `+resolved`: the `resolved_by_adjudication` class of the
	// partition was invisible and the sum could not add up. The plurality of the decision base is recorded
	// too (distinct + voters + max per operator), from the jury that decided.
	job.AuditDistinctVoters = uint64(verdictDistinctOps)
	job.AuditVoters = uint64(verdictVoters)
	job.AuditMaxOperatorVotes = uint64(verdictMaxOp)
	job.State = job.State + "+resolved+adjudicated"
	if err := k.Job.Set(ctx, job.JobId, job); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	k.clearAuditCommittee(ctx, job.JobId) // audit adjudicated: purge the anchored seats
	return &types.MsgAdjudicateDisputeResponse{}, nil
}
