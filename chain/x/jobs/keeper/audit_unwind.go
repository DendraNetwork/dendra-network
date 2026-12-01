package keeper

import (
	"context"
	"strconv"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// unwindStrandedRetention undoes a retention no audit can ever conclude, instead
// of deferring it again.
//
// The deferral sites (a jury under the floor, a committee below quorum, and since epoch 14 a missing
// decentralised seed) reschedule forever, on purpose: releasing to the miner after N
// attempts would make evasion free, and clawing back would punish an honest primary for a network
// failure. The price is that held escrow can grow without bound on a thin network. This function pays
// that price down without reopening either hole: the client is refunded, the miner is neither paid
// nor slashed, and its stake and the dispute bond stay intact. Silence yields zero instead of a free
// pass.
//
// Dormant by default, and dormant means byte-identical: at `audit_unwind_blocks = 0` the first branch
// returns before reading anything else, so every deferral behaves as it did before this file existed.
// The tests drive that property, since "dormant by default" is otherwise only an intention.
//
// Fail closed on the date, in every way it can fail: `HeldSince` unreadable, absent while a debt
// exists, or later than the current height all return false, and the caller defers as before. An
// unknown age is never a licence to unwind: the deferral sites exist so that nobody loses to a network
// failure, and undoing a debt whose age cannot be established would be exactly that.
//
// The order of the checks is the contract. Every refusal happens before any mutation, and once
// `refundRetainedToClient` has moved money the function commits: it returns true even if a later
// persistence fails, and logs it loudly. Returning false after the refund would let the caller defer
// a job that has already been settled, refunded and rescheduled, the one outcome worse than either
// branch alone.
//
// One exception, G8: while the registry is enforced, a job whose judge model is revoked is judged by no
// jury of that judge, so when its unwind comes the audit closes as never audited instead, the held pay
// released to the primary (audit_judge_revoked.go::closeUnjudged). Since R233 the lottery first draws such a
// job on the judge in force, at each of its draws (audit_judge_revoked.go::drawOnTheJudgeInForce); the unwind
// reaches it when no jury of the judge in force was seated by then. A bound reached for want of a decentralised
// seed while a judge in force can seat a jury at the floor is not this exception, in the lottery
// (unwindSeedOutage) as in a rejudge (unwindStrandedRejudge): only the seed is missing, and the trade is undone.
//
// It returns true when the retention was unwound and the caller must not defer.
func (k Keeper) unwindStrandedRetention(ctx context.Context, h int64, jobId string, p types.Params) bool {
	return k.unwindRetention(ctx, h, jobId, p, false, false)
}

// unwindStrandedRejudge is the stranded retention above, undone even though the job's judge is revoked, for the
// bound of an audit that waits for a decentralised seed while a judge in force could judge it: its callers have
// found a judge in force whose servers in the job's pool seat a jury at the floor, a count that does not depend on
// the seed (audit_judge_revoked.go::rejudgeRevokedAudit tests that floor before the seed; unwindSeedOutage makes
// the lottery's own test). Only the seed is missing then, which the proposer of the block controls; closing the
// audit as never audited would let that proposer pay the primary, so the trade is undone as the lottery's bound
// undoes a job of a judge in force: the client refunded, the primary neither paid nor slashed, its stake and the
// bond intact. Same age gate, same dormant switch, same order of checks.
func (k Keeper) unwindStrandedRejudge(ctx context.Context, h int64, jobId string, p types.Params) bool {
	return k.unwindRetention(ctx, h, jobId, p, false, true)
}

// unwindSeedOutage is the bound of the lottery's deferral for want of a decentralised seed
// (audit_sampling.go::runOptimisticAudit). A job whose judge model is revoked, while a judge in force exists whose
// servers in the job's pool seat a jury at the floor (audit_judge_revoked.go::juryOfTheJudgeInForce, the test the
// lottery's draw makes in drawOnTheJudgeInForce), would be drawn on that judge with a seed: the trade is undone as
// at the bound of a rejudge (unwindStrandedRejudge), the client refunded and the primary neither paid nor slashed,
// as for a job of a judge in force. Below that floor, or with no judge in force, a seed would seat no jury of the
// judge in force either, and the stranded retention above, with its G8 exception, closes the job as never audited:
// the outcome there does not depend on the seed, and the proposer of the block chooses nothing. The seat count
// does not depend on `seed` (drawAuditMembers seats every candidate up to the size); the parties are excluded as
// the lottery excludes them, the governance account standing for the disputer of a job no human disputed. A job
// that cannot be read is left to unwindStrandedRetention, which refuses it before any mutation; a jury pool that
// cannot be read defers the job, nothing moved: an unknown pool is no licence to undo or to release.
//
// `pools` is the memo of the caller's pass, one per call of runOptimisticAudit: the miners are walked once per
// anchor and judge in force while no job settles (200 walks of 1 205 miners in one block before, in
// o1_rejudge_cost_test.go::TestO1_SeedOutageCostWhenTheOnlyJudgeIsRevoked). Every refusal of the unwinds returns
// before any mutation, so a job that is not settled changes nothing a jury filter reads; a settled one may have
// billed the missed draws of the jury it cleared, and the memo is dropped then, as the lottery drops it after an
// unwind (`juryPools.forget`).
func (k Keeper) unwindSeedOutage(ctx context.Context, h int64, seed, jobId string, p types.Params, pools *juryPools) (settled bool) {
	defer func() {
		if settled {
			pools.forget()
		}
	}()
	job, err := k.Job.Get(ctx, jobId)
	if err != nil || !k.auditUnjudgeable(ctx, p, job) {
		return k.unwindStrandedRetention(ctx, h, jobId, p)
	}
	if !jobIsDisputed(job.State) {
		job.Disputer, _ = k.addressCodec.BytesToString(k.GetAuthority()) // the lottery's disputer of record
	}
	exIDs, exOps := k.juryExclusions(ctx, jobId, job.MinerId, job.Disputer)
	_, _, seats, err := k.juryOfTheJudgeInForce(ctx, h, seed, p, job, pools, exIDs, exOps)
	if err != nil {
		sdk.UnwrapSDKContext(ctx).Logger().Error("jury pool of the judge in force unreadable at the seed outage's bound -> deferred, nothing moved. An unknown pool is no licence to undo or to release.",
			"job_id", jobId, "err", err.Error())
		return false
	}
	if seats {
		return k.unwindStrandedRejudge(ctx, h, jobId, p)
	}
	return k.unwindStrandedRetention(ctx, h, jobId, p)
}

// unwindClosedSealedJury unwinds the retention of an audit whose sealed jury has finished voting
// without concluding (epoch 16). Its reveals can no longer change, so every later tally would read the
// same electorate: a deferral would wait for nothing. The age gate and the dormant switch of
// `audit_unwind_blocks` are therefore not read, and the client is refunded at the end of the last
// round instead of a day later. Everything else is the unwind above: the miner is neither paid nor
// slashed, its stake and the bond are intact, and an unknown retention is not unwound.
func (k Keeper) unwindClosedSealedJury(ctx context.Context, h int64, jobId string, p types.Params) bool {
	return k.unwindRetention(ctx, h, jobId, p, true, false)
}

// unwindRetention is the unwind of the three entries above: `closedJury` for unwindClosedSealedJury, `rejudge`
// for unwindStrandedRejudge, neither for unwindStrandedRetention.
func (k Keeper) unwindRetention(ctx context.Context, h int64, jobId string, p types.Params, closedJury, rejudge bool) bool {
	// (0) Dormant: read nothing, touch nothing, decide nothing. A closed sealed jury has no such
	// switch: its vote is over.
	if !closedJury && p.AuditUnwindBlocks == 0 {
		return false
	}
	// (1) Is there a debt at all? No retention means there is nothing to unwind; the deferral is then
	// about the audit itself and must proceed untouched. A read error is treated as "no" for the same
	// reason as the date below: not knowing is not a licence.
	held, errHeld := k.HeldFee.Get(ctx, jobId)
	if errHeld != nil || held == 0 {
		return false
	}
	// (2) The age. `HeldSince` is the twin key of `HeldFee`, and a debt without its date is the case
	// this must refuse, because the age is the only thing that distinguishes "stranded" from "still
	// being verified".
	if h < 0 {
		return false // a negative height is not a height; refuse rather than convert it
	}
	now := uint64(h)
	// The age is the stranded test; a closed sealed jury needs none (its vote is over), and reads the
	// date only for the record.
	since, errSince := k.HeldSince.Get(ctx, jobId)
	if !closedJury {
		if errSince != nil {
			sdk.UnwrapSDKContext(ctx).Logger().Error("retention held with no readable date -> deferred as before, never unwound. An age that cannot be established is not an age.",
				"job_id", jobId, "held", held)
			return false
		}
		if now < since {
			// A date in the future. Subtracting would wrap around on uint64 and yield an enormous age, so the
			// unwind would fire on the youngest debts.
			sdk.UnwrapSDKContext(ctx).Logger().Error("held_since is ahead of the current height -> deferred. The subtraction would wrap and read as a very old debt.",
				"job_id", jobId, "held_since", since, "height", h)
			return false
		}
		if now-since < p.AuditUnwindBlocks {
			return false // too young: the audit still has time to conclude, which is the normal case
		}
	}
	age := uint64(0)
	if errSince == nil && now >= since {
		age = now - since
	}
	reason := "no audit could conclude within audit_unwind_blocks -> the trade is undone, not judged"
	if closedJury {
		reason = "the sealed jury finished voting without reaching the bar -> the trade is undone, not judged"
	}
	// (3) The job. Without it there is nothing to mark and no client to name; refuse before mutating.
	job, errJob := k.Job.Get(ctx, jobId)
	if errJob != nil {
		return false
	}
	// G8: a job whose judge model is revoked, which no jury of the judge in force took by its bound, and whose
	// work was done on a registered model: the trade is not undone, the audit closes as never audited
	// (audit_judge_revoked.go). Not at the bound of a rejudge that waits for a seed (`rejudge`): a judge in
	// force could judge it there, and the trade is undone below as any stranded retention.
	if !rejudge && k.auditUnjudgeable(ctx, p, job) {
		if err := k.closeUnjudged(ctx, job); err != nil {
			sdk.UnwrapSDKContext(ctx).Logger().Error("audit of a revoked judge not persisted after its release -> the release stands and the job may be re-examined. A paid retention is removed with its payment, so it is not paid twice.",
				"job_id", jobId, "err", err.Error())
		}
		return true
	}
	// The primary may be absent (evicted, or carried in by an import). `refundRetainedToClient`
	// tolerates a nil miner (only the Demand reversal is skipped), and the client is refunded either
	// way: the retention belongs to the client, whatever happened to the miner.
	var miner *types.Miner
	if m, errMiner := k.Miner.Get(ctx, job.MinerId); errMiner == nil {
		miner = &m
	}

	// G90, read before anything moves: the reveals are purged with the seats below, and `held` is the
	// retained part the client is about to get back (judge_pay.go::unwoundHonestDue).
	var honestDue uint64
	if closedJury {
		honestDue = k.unwoundHonestDue(ctx, &job, miner, held, p)
	}

	// Past this line the function commits.
	refunded := k.refundRetainedToClient(ctx, &job, p, miner)
	if honestDue > 0 {
		if err := k.noteUnwoundHonest(ctx, job.MinerId, honestDue); err != nil {
			sdk.UnwrapSDKContext(ctx).Logger().Error("G90 due not recorded -> the unwind stands, the honest primary is not paid for this job.",
				"job_id", jobId, "miner_id", job.MinerId, "due", honestDue, "err", err.Error())
			honestDue = 0
		}
	}
	if miner != nil {
		if err := k.Miner.Set(ctx, miner.MinerId, *miner); err != nil {
			// Best-effort, and logged. A reversed Demand that does not persist leaves a stale figure, a
			// reporting defect; returning false here would leave a settled job scheduled for another
			// audit, a correctness defect. The smaller one is taken and named.
			sdk.UnwrapSDKContext(ctx).Logger().Error("miner not persisted after unwind (Demand reversal lost) -> the unwind stands, the figure is stale.",
				"job_id", jobId, "miner_id", job.MinerId, "err", err.Error())
		}
	}
	// The dispute bond is returned, by the module's own rule. `resolveDisputedAudit` states it in full:
	// return when the disputer is right or when no instance remains, confiscate when it is wrong, and
	// keep it in escrow while an instance is still possible. An unwind is the case where no instance
	// remains, since no committee will ever rule on this job. Keeping it in escrow here, on a job that
	// is now resolved, would strand the bond forever on a state nothing revisits; confiscating it would
	// sanction a disputer no committee ever found wrong. The unwind's "bond intact" and that rule agree,
	// and this is the branch where they meet.
	if job.DisputeBond > 0 {
		if err := k.refundDisputeBond(ctx, &job); err != nil {
			sdk.UnwrapSDKContext(ctx).Logger().Error("dispute bond not returned on unwind -> it stays escrowed on a resolved job. The unwind stands; this bond needs a manual look.",
				"job_id", jobId, "bond", job.DisputeBond, "err", err.Error())
		}
	}
	// The jurors are released: there is nothing left to vote on, and holding their seats would keep
	// them impossible to evict for an audit that will never conclude.
	k.clearAuditCommittee(ctx, jobId)
	// `resolved` carries the anti-replay, as everywhere else in this module; `unwound` names why, so a
	// reader never mistakes it for a verdict. No `clawed`, no `vindicated`: no committee ruled.
	job.State = job.State + "+resolved+unwound"
	if err := k.Job.Set(ctx, jobId, job); err != nil {
		sdk.UnwrapSDKContext(ctx).Logger().Error("job state not persisted after unwind -> the refund stands and the job may be re-examined. Money is not double-spent: HeldFee is already consumed, so a second pass finds no debt.",
			"job_id", jobId, "err", err.Error())
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	sdkCtx.Logger().Info("retention unwound — the client is refunded, the miner is neither paid nor slashed, its stake and bond are intact. No sanction: an audit that cannot conclude is not a verdict.",
		"job_id", jobId, "held_since", since, "height", h, "age", age,
		"audit_unwind_blocks", p.AuditUnwindBlocks, "refunded", refunded, "closed_sealed_jury", closedJury)
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
		"audit_retention_unwound",
		sdk.NewAttribute("job_id", jobId),
		sdk.NewAttribute("reason", reason),
		sdk.NewAttribute("age_blocks", strconv.FormatUint(age, 10)),
		sdk.NewAttribute("refunded", strconv.FormatUint(refunded, 10)),
		sdk.NewAttribute("honest_due", strconv.FormatUint(honestDue, 10)),
	))
	return true
}
