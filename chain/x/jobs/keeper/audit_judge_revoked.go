package keeper

import (
	"context"
	"strconv"
	"strings"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// G8: a revoked judge decides no audit; the judge in force judges it again (R233).
//
// A job is frozen on a judge model at opening (`job_models.go::jobModelsAt`). Governance revokes a model
// in an emergency, for a judge that is broken or biased, and the revocation reaches the jobs in flight.
// While the registry is enforced, a verdict in the open naming a revoked judge was already refused
// (`job_models.go::commitModelAllowed`); a sealed verdict was not, so a revoked judge could still seal,
// reveal, convict and be paid. Refusing its votes alone is not enough either: an audit that receives no
// vote is unwound, the client refunded and the primary paid nothing, for work done on a registered model.
//
// The rule, registry enforced, for an optimistic payment whose frozen judge is revoked:
//   - no vote of the revoked judge decides: its seals and reveals are refused (`msg_server_verdict.go`), on
//     either jury; a permissionless adjudication is refused (`msg_server_adjudicate.go::AdjudicateDispute`);
//     no tally reads the votes cast while it was in force (`resolveDisputedAudit` leaves such an audit to
//     the pass below); the end of a commit phase neither bills nor replaces its seats
//     (`audit_round.go::closeCommitPhase`).
//   - the audit is judged again (R233) when a judge model is in force (`judgeInForceFor`) and the job's own
//     pool seats a jury of it at the floor: at its deadline (`closeRevokedJudgeAudits`, `rejudgeRevokedAudit`)
//     the juries of the revoked judge are purged unbilled, the job is frozen on the judge in force, and a new
//     sealed jury is drawn on it, with the rules of every audit jury: the job's frozen pool, the parties
//     excluded, a decentralised seed, its own commit and reveal phases, its replacement rounds, its deadline,
//     its tally, its missed draws and its pay. In the lottery a selected job is drawn on the judge in force the
//     same way (`drawOnTheJudgeInForce`), so a job below the jury floor of its revoked judge is audited as soon
//     as the judge in force seats one. The retention stays held, the dispute bond in escrow, and the new jury
//     decides as any jury does: a cheater slashed and the client refunded, an honest primary vindicated.
//   - otherwise the audit closes as if the job had never been drawn (`closeUnjudged`), the rule before R233:
//     no slash and no clawback; the held pay is released to the primary and the retained cut paid, as the
//     lottery does for a job it does not draw (`releaseHeld`); the client gets back nothing beyond the normal
//     settlement; a dispute bond is returned, since no instance remains; no missed draw is billed
//     (`judge.go::recordMissedDraws`). That is the case with no judge in force, with one that the job's pool
//     cannot seat at the floor, and for a dispute that summoned no jury (`auditSummoned`). The unwind of the
//     lottery's jury-floor deferral closes the same way (`audit_unwind.go::unwindRetention`). Below the floor the
//     outcome does not depend on the seed: the floor is tested first, since the seat count does not depend on it.
//     A bound reached for want of a seed while a judge in force can seat a jury at the floor, in the lottery or
//     in a rejudge, undoes the trade instead (below, and `audit_unwind.go::unwindSeedOutage`).
//
// The bound: a rejudge freezes the job on a judge that is not revoked, a revocation cannot be undone and an id
// is never registered twice (`x/modelregistry/keeper/msg_server_model.go::RevokeModel`, `RegisterModel`), so
// each rejudge of a job needs a new revocation and spends one judge model of the registry: it cannot loop.
// Above the floor, a missing decentralised seed moves the deadline by `auditDeferStride` rather than closing the
// audit, which would let a proposer that withholds the seed pay a cheater. The stranded-retention bound
// (`audit_unwind_blocks`) then undoes the trade, as it does for a job of a judge in force whose seed never came
// (`audit_sampling.go::runOptimisticAudit`): the client refunded, the primary neither paid nor slashed
// (`audit_unwind.go::unwindStrandedRejudge`). Closing it as never audited there would let the proposer of the
// block where the bound falls pay the primary by withholding the seed. The lottery's own bound treats a job of a
// revoked judge the same way while a judge in force can seat a jury of it at the floor
// (`audit_unwind.go::unwindSeedOutage`).
// The judges' pay (R234): a unit counted at a reveal made while the judge was in force stays due
// (`judge_pay.go::noteJudgeSeat`); the new jury is paid by the ordinary rule, one unit per judgement revealed
// in time. A seat reveals once per jury, so each jury pays at most its size: before the revocation an audit
// may hold two juries, an audit jury and the redo jury of a human dispute, and each rejudge adds one.
//
// Registry not enforced: nothing changes. A revocation after the audit concluded changes nothing either:
// every path above skips a resolved job. A redundant job is out of this rule: its dispute is decided by its
// deadline, innocence by default, on no vote of a judge (`auditUnjudgeable`).

// judgeRevoked reports whether the registry is enforced and the judge model `job` was frozen on has been
// revoked. Only a revocation the registry records counts: a record that cannot be read is no revocation,
// because this answer releases a held payment without an audit, and an unknown state is never a licence
// for that; such an audit runs as before. A job that names no judge is out of this rule.
func (k Keeper) judgeRevoked(ctx context.Context, p types.Params, job types.Job) bool {
	if !p.EnforceModelRegistry || job.JudgeModelId == "" {
		return false
	}
	m, ok := k.modelRegistryKeeper.GetModel(ctx, job.JudgeModelId)
	return ok && m.RevokedHeight != 0
}

// auditUnjudgeable reports whether `job` is an optimistic payment, with its primary, whose judge is
// revoked: the audit the rule closes. A redundant job's dispute is decided on re-commits of the work
// model and is left as it is.
func (k Keeper) auditUnjudgeable(ctx context.Context, p types.Params, job types.Job) bool {
	return jobIsOptimistic(job.State) && job.MinerId != "" && k.judgeRevoked(ctx, p, job)
}

// refuseRevokedJudge is the refusal SealVerdict and RevealVerdict share: a verdict on job `jobId` whose
// judge is revoked. Fail closed while the registry is enforced: unreadable params or an unreadable job
// refuse, as `commitModelAllowed` refuses a commit whose models it cannot check.
func (k Keeper) refuseRevokedJudge(ctx context.Context, jobId string) error {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if !p.EnforceModelRegistry {
		return nil
	}
	job, err := k.Job.Get(ctx, jobId)
	if err != nil {
		return errorsmod.Wrap(sdkerrors.ErrLogic, "job unreadable: its judge cannot be checked (fail-closed refusal)")
	}
	if k.judgeRevoked(ctx, p, job) {
		return errorsmod.Wrapf(sdkerrors.ErrUnauthorized,
			"judge model %q of this job is revoked: its verdicts are refused; the audit is judged again by the judge in force at its deadline, or closes as never audited", job.JudgeModelId)
	}
	return nil
}

// closeRevokedJudgeAudits judges again or closes, at height `h`, the audits due on either deadline queue
// whose judge is revoked, before `runAuditResolveTimeout` and `runAppealResolveTimeout` tally them, with the
// block's seed `seed`. It walks the same due entries as those passes (every height up to `h`,
// `auditMaxPerBlock` per queue, oldest first) and removes none: the pass that owns the entry finds the job
// resolved, or judged by its new jury, which is still voting, and books its deadline again. A job due twice is
// rejudged once: the second entry finds it frozen on a judge in force. Unreadable params, like for those
// passes, do nothing.
//
// The jury pools of the pass are memoised (`juryPoolOf`, one `juryPools` per call): when the only judge is
// revoked, every audit of the block asks for the pool of the same judge in force on the same anchor, and each
// question was a walk over every miner (400 walks of 2 405 miners, 3.8 s, in
// o1_rejudge_cost_test.go::TestO1_RejudgeCostWhenTheOnlyJudgeIsRevoked; one walk now). The memo holds for the
// whole pass because nothing the pass writes is read by a jury filter. The filters read the miner's record
// (`servesAudit`, `appendJuror`: its models and its stake), its registration, its last commit, its presence, its
// judge declaration, its last verdict and its missed draws (`auditJuryPool`). The pass slashes nobody and writes
// none of those but the missed draws, which only `recordMissedDraws` bills, and it returns before billing when the
// job names a judge that cannot serve: every job here names its revoked judge when its juries are cleared (the
// rejudge purges before it freezes the job on the judge in force, `closeUnjudged` and the stranded bound keep the
// revoked judge). The lottery drops its memo after an unwind for that reason (`juryPools.forget`); this pass has
// no unwind that bills.
func (k Keeper) closeRevokedJudgeAudits(ctx context.Context, h int64, seed string) error {
	p, err := k.Params.Get(ctx)
	if err != nil || !p.EnforceModelRegistry {
		return nil
	}
	pools := newJuryPools()
	for _, queue := range []collections.KeySet[collections.Pair[int64, string]]{k.PendingAuditResolve, k.PendingAppealResolve} {
		var due []string
		if err := queue.Walk(ctx,
			new(collections.Range[collections.Pair[int64, string]]).
				EndExclusive(collections.PairPrefix[int64, string](h+1)),
			func(key collections.Pair[int64, string]) (bool, error) {
				due = append(due, key.K2())
				return len(due) >= auditMaxPerBlock, nil
			}); err != nil {
			return err
		}
		for _, jobId := range due {
			job, jErr := k.Job.Get(ctx, jobId)
			if jErr != nil || !jobIsDisputed(job.State) || jobIsResolved(job.State) || !k.auditUnjudgeable(ctx, p, job) {
				continue // absent, already resolved, or judged by its jury: the deadline pass decides
			}
			outcome, err := k.rejudgeRevokedAudit(ctx, h, seed, p, job, pools)
			if err != nil {
				return err
			}
			if outcome != rejudgeImpossible {
				continue
			}
			if err := k.closeUnjudged(ctx, job); err != nil {
				return err
			}
		}
	}
	return nil
}

// auditRejudgeDomain separates the draw of a rejudge from the lottery's draw and from the replacement rounds
// of the same job; the judge's id, appended, separates two rejudges of one job.
const auditRejudgeDomain = "dendra/audit-rejudge/v1|"

// judgeInForceFor returns the judge model in force at height `h` (`CurrentOfKind`, the registry's schedule,
// which skips a revoked or retired judge and hands back to the previous active one) when it is not the judge
// `job` is frozen on and it can still serve (`servableModel`): the judge of the same kind a rejudge draws on.
func (k Keeper) judgeInForceFor(ctx context.Context, h int64, job types.Job) (string, bool) {
	m, ok := k.modelRegistryKeeper.CurrentOfKind(ctx, modelregistrytypes.ModelKind_MODEL_KIND_JUDGE, h)
	if !ok || m.Id == job.JudgeModelId {
		return "", false
	}
	if _, ok := k.servableModel(ctx, m.Id); !ok {
		return "", false
	}
	return m.Id, true
}

// auditSummoned reports whether a jury was ever summoned for the audit of `jobId`: an audit jury or a redo
// jury anchored, a selection by the lottery that waits for a jury (`AuditSelected`), or a lottery that has
// not run yet (`lotteryPending`), which `resolveDisputedAudit` counts as a summons too: otherwise a primary
// could dispute its own job and be released at the dispute's deadline before the lottery decided. A dispute
// that summoned none has no jury to draw again, and closes as never audited as before R233. A selection or a
// lottery entry that cannot be read counts as summoned, as in `resolveDisputedAudit`: an unknown summons never
// releases.
func (k Keeper) auditSummoned(ctx context.Context, jobId string) bool {
	if _, ok := k.auditCommitteeAllowed(ctx, jobId); ok {
		return true
	}
	if _, ok := k.redoCommitteeAllowed(ctx, jobId); ok {
		return true
	}
	if selected, err := k.AuditSelected.Has(ctx, jobId); selected || err != nil {
		return true
	}
	pending, err := k.lotteryPending(ctx, jobId)
	return pending || err != nil
}

// rejudgeOutcome is what rejudgeRevokedAudit did with the audit of a revoked judge.
type rejudgeOutcome int

const (
	// rejudgeImpossible: no judge in force can take the audit; the caller closes it as never audited.
	rejudgeImpossible rejudgeOutcome = iota
	// rejudgeSeated: a jury of the judge in force is seated and the audit runs again.
	rejudgeSeated
	// rejudgeWaiting: no decentralised seed at this height; the deadline moved, or the stranded retention
	// was undone by its bound (`unwindStrandedRejudge`).
	rejudgeWaiting
)

// rejudgeRevokedAudit judges again the audit of `job`, whose judge is revoked (`auditUnjudgeable`), at its
// deadline `h` (R233). Nothing is drawn, and the caller closes the audit as never audited, when no other judge
// is in force (`judgeInForceFor`), when the jury is not sealed (a registry enforced requires sealed verdicts,
// `types/params_judges.go::Params.validateJudges`), when no jury was ever summoned (`auditSummoned`), or when
// the job's pool seats fewer of the judge in force's servers than the floor (`effectiveSlashFloor`), which is
// tested before the seed, since the seat count does not depend on it. Above the floor and without a
// decentralised seed nothing is seated, on a seed the proposer could choose: the deadline moves by
// `auditDeferStride`, until the stranded-retention bound undoes the trade (`unwindStrandedRejudge`): the client
// refunded, the primary neither paid nor slashed, as the lottery's bound undoes a job whose seed never came.
//
// Otherwise the audit runs again on the judge in force. The juries of the revoked judge are purged first,
// while the job still names it, so `clearAuditCommittee` bills none of their seats (`recordMissedDraws`); the
// origin of a human dispute is kept; a selection the lottery still holds is withdrawn, since the audit is
// drawn here; the job is frozen on the judge in force; the new jury is anchored with its weights and its date
// and opens round 1 of a sealed clock with the params' phases and rounds; its deadline is the end of its reveal
// phase. The jury is drawn from the job's frozen pool, the parties excluded, as every audit jury
// (`auditJuryPool`, `juryExclusions`), on a domain of its own. The retention, the bond and the disputer are
// untouched: the new jury's conclusion settles them by the ordinary rules. The pool comes from the pass's memo
// (`juryPoolOf`, keyed by the anchor and the judge in force), as in the lottery's `juryOfTheJudgeInForce`.
func (k Keeper) rejudgeRevokedAudit(ctx context.Context, h int64, seed string, p types.Params, job types.Job, pools *juryPools) (rejudgeOutcome, error) {
	judge, ok := k.judgeInForceFor(ctx, h, job)
	if !ok || !p.SealedVerdicts || !k.auditSummoned(ctx, job.JobId) {
		return rejudgeImpossible, nil
	}
	alt := job
	alt.JudgeModelId = judge
	pool := k.juryPoolOf(ctx, job.JobId, alt, pools)
	if pool.err != nil {
		return rejudgeImpossible, pool.err
	}
	exIDs, exOps := k.juryExclusions(ctx, job.JobId, job.MinerId, job.Disputer)
	members := drawMembersWithDomain(auditRejudgeDomain+judge+"|", seed, job.JobId, pool.partyFiltered(exIDs, exOps), pool.size)
	// The floor before the seed: how many seats a draw fills does not depend on its seed (drawMembersWithDomain
	// seats every candidate up to the size), so below the floor the audit closes as never audited with a seed or
	// without, and the proposer of the block chooses nothing by withholding it.
	if len(members) < effectiveSlashFloor(p) {
		return rejudgeImpossible, nil
	}
	// Without a decentralised seed the members just drawn are not seated: the proposer could have chosen that seed.
	if _, decentralized := k.committeeBaseSeedSourced(ctx, seed); !decentralized && p.CommitteeSeedSource == 1 {
		if k.unwindStrandedRejudge(ctx, h, job.JobId, p) {
			return rejudgeWaiting, nil
		}
		return rejudgeWaiting, k.PendingAuditResolve.Set(ctx, collections.Join(h+auditDeferStride, job.JobId))
	}
	if err := k.purgeRevokedJuries(ctx, job.JobId); err != nil {
		return rejudgeImpossible, err
	}
	if err := k.removePendingAudit(ctx, job.JobId); err != nil {
		return rejudgeImpossible, err
	}
	revoked := job.JudgeModelId
	job.JudgeModelId = judge
	if err := k.Job.Set(ctx, job.JobId, job); err != nil {
		return rejudgeImpossible, err
	}
	if err := k.anchorCommittee(ctx, job.JobId, strings.Join(members, ",")); err != nil {
		return rejudgeImpossible, err
	}
	round, err := k.openSealedRound(ctx, job.JobId, h, p)
	if err != nil {
		return rejudgeImpossible, err
	}
	if err := k.PendingAuditResolve.Set(ctx, collections.Join(round.RevealEnd, job.JobId)); err != nil {
		return rejudgeImpossible, err
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("audit_rejudged",
		sdk.NewAttribute("job_id", job.JobId),
		sdk.NewAttribute("revoked_judge_model_id", revoked),
		sdk.NewAttribute("judge_model_id", judge),
		sdk.NewAttribute("committee", strings.Join(members, ",")),
		sdk.NewAttribute("commit_end", strconv.FormatInt(round.CommitEnd, 10)),
		sdk.NewAttribute("reveal_end", strconv.FormatInt(round.RevealEnd, 10)),
	))
	return rejudgeSeated, nil
}

// drawOnTheJudgeInForce is the lottery's side of R233: a job due for its audit draw whose judge is revoked
// (`auditUnjudgeable`) is drawn on the judge in force (`judgeInForceFor`) when the job's pool of that judge's
// servers, the parties excluded (`exIDs`, `exOps`), seats at least the floor; it returns the job frozen on
// that judge and the jury, which the lottery then anchors and opens as any jury it draws. Otherwise it
// returns ok=false and the lottery draws on the job's own judge as before, so a job below the floor keeps its
// deferral and its bound (`audit_unwind.go::unwindRetention`, which closes it as never audited). The pool comes
// from the lottery's memo (`juryPoolOf`), keyed by the judge.
func (k Keeper) drawOnTheJudgeInForce(ctx context.Context, h int64, seed string, p types.Params, job types.Job, pools *juryPools, exIDs, exOps map[string]bool) (types.Job, []string, bool, error) {
	alt, members, ok, err := k.juryOfTheJudgeInForce(ctx, h, seed, p, job, pools, exIDs, exOps)
	if err != nil || !ok {
		return job, nil, false, err
	}
	// A human dispute may hold a redo jury anchored under the revoked judge: purged, so that none of its votes
	// decides once the job names the judge in force. Nothing it purges changes who may sit (it bills no seat).
	if err := k.purgeRevokedJuries(ctx, job.JobId); err != nil {
		return job, nil, false, err
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("audit_rejudged",
		sdk.NewAttribute("job_id", job.JobId),
		sdk.NewAttribute("revoked_judge_model_id", job.JudgeModelId),
		sdk.NewAttribute("judge_model_id", alt.JudgeModelId),
		sdk.NewAttribute("committee", strings.Join(members, ",")),
	))
	return alt, members, true, nil
}

// juryOfTheJudgeInForce is the draw of drawOnTheJudgeInForce, without its effects: the job frozen on the judge in
// force and the jury drawn from its pool, ok=false when `job` is not an audit of a revoked judge, when no judge is
// in force, or when the jury is below the floor. How many seats it fills does not depend on `seed`
// (drawAuditMembers seats every candidate up to the size), so the lottery's bound during a seed outage reads its
// ok as it would read it with a seed (`audit_unwind.go::unwindSeedOutage`).
func (k Keeper) juryOfTheJudgeInForce(ctx context.Context, h int64, seed string, p types.Params, job types.Job, pools *juryPools, exIDs, exOps map[string]bool) (types.Job, []string, bool, error) {
	if !k.auditUnjudgeable(ctx, p, job) {
		return job, nil, false, nil
	}
	judge, ok := k.judgeInForceFor(ctx, h, job)
	if !ok {
		return job, nil, false, nil
	}
	alt := job
	alt.JudgeModelId = judge
	pool := k.juryPoolOf(ctx, job.JobId, alt, pools)
	if pool.err != nil {
		return job, nil, false, pool.err
	}
	members := drawAuditMembers(seed, job.JobId, pool.partyFiltered(exIDs, exOps), pool.size)
	if len(members) < effectiveSlashFloor(p) {
		return job, nil, false, nil
	}
	return alt, members, true, nil
}

// purgeRevokedJuries purges the juries of `jobId` before a rejudge, with their seals, reveals, clocks, dates
// and selection (`clearAuditCommittee`), while the stored job still names its revoked judge, so no seat is
// billed (`recordMissedDraws`); the origin of a human dispute (`humanDisputeKey`) is written back, since the
// dispute goes on.
func (k Keeper) purgeRevokedJuries(ctx context.Context, jobId string) error {
	human, hErr := k.AuditCommittee.Get(ctx, humanDisputeKey(jobId))
	k.clearAuditCommittee(ctx, jobId)
	if hErr == nil && strings.TrimSpace(human) != "" {
		return k.AuditCommittee.Set(ctx, humanDisputeKey(jobId), human)
	}
	return nil
}

// removePendingAudit withdraws every lottery entry of `jobId` (`PendingAudit`, walked in its order): a job
// whose audit jury a rejudge anchors is drawn, and a second draw would replace that jury or release its pay.
func (k Keeper) removePendingAudit(ctx context.Context, jobId string) error {
	var keys []collections.Pair[int64, string]
	if err := k.PendingAudit.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		if key.K2() == jobId {
			keys = append(keys, key)
		}
		return false, nil
	}); err != nil {
		return err
	}
	for _, key := range keys {
		if err := k.PendingAudit.Remove(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// closeUnjudged closes the audit of `job` as never audited: the held pay released to the primary with the
// deferred burn and the retained cut (`releaseHeld`, the lottery's branch for a job it does not draw), a
// dispute bond returned, the job marked `+resolved+judgerevoked` (`resolved` carries the anti-replay,
// `judgerevoked` says that no jury ruled and why), and the juries purged, the missed draws counted first
// by `clearAuditCommittee`, which bills none on a revoked judge. The judge pay units the jury revealed while
// the judge was in force stay due (R234, `judge_pay.go::noteJudgeSeat`): at most one per seat.
func (k Keeper) closeUnjudged(ctx context.Context, job types.Job) error {
	k.releaseHeld(ctx, &job)
	if err := k.refundDisputeBond(ctx, &job); err != nil {
		return err
	}
	job.State = job.State + "+resolved+judgerevoked"
	if err := k.Job.Set(ctx, job.JobId, job); err != nil {
		return err
	}
	k.clearAuditCommittee(ctx, job.JobId)
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent(
		"audit_closed_judge_revoked",
		sdk.NewAttribute("job_id", job.JobId),
		sdk.NewAttribute("judge_model_id", job.JudgeModelId),
		sdk.NewAttribute("reason", "the job's judge model is revoked: no jury can rule, the audit closes as never audited"),
	))
	return nil
}
