package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The judges' pay (consensus epoch 16, G40 and G58).
//
// Where the money comes from: `judge_share_bps` of every optimistic job's fee, taken from the
// miner's part at settlement (msg_server_settle_semantic.go), retained with the job like the three
// shares of the cut, sent to the emission module at finality (`payRetainedCut`) and given back to the
// client on a refund (`refundRetainedCut`). The emission module counts it in JudgeFees and adds a
// complement from its Reserve, under its single outflow cap and the judges' own cap.
//
// What is paid: a seat whose vote, valid or invalid, was revealed in time, on an audit or a
// re-adjudication jury, counted at the reveal. An abstention answers and is not billed, but it is not
// paid (R166): only a judgement is. Two seats of one identity count twice; the draw follows the stake,
// so splitting a stake buys no extra seat.
//
// How it is shared: one clock for every judge, the emission epoch. Each epoch reads the units counted
// since the last one and forgets them (`TakeJudgeSeats`); presence pays every unit at one rate,
// weighted multiplies each unit by the judge's weight in the last list the signer posted. A judge
// absent from that list, or no list at all, is paid nothing, and what is not paid stays in JudgeFees.
//
// Written limit: in presence mode a blind "valid" is paid until the traps catch it; the caps bound
// what that costs.

// noteJudgeSeat counts one unit for a vote revealed in time. Nothing is counted while the pay is off,
// so turning it on never pays seats judged before.
//
// Written limit (R234, follow-up s14 of G8): a unit counted here is due whatever becomes of the audit. When
// the job's judge model is revoked afterwards, its jury decides nothing (audit_judge_revoked.go): the audit
// is judged again by the judge in force or closes as never audited (`closeUnjudged`), and the units that jury
// revealed while the model was in force stay due, as votes of good faith under a model in service. A seat
// reveals once (`msg_server_verdict.go::RevealVerdict`), so they are at most the jury's size per jury
// (`policy_params.go::effectiveAuditDrawSize`; 15 at the mainnet genesis, the table's
// jobs.params.audit_committee_draw_size). They are not taken back at the closure: units are counted per judge,
// not per audit, and an emission epoch passed in between would take back the unit of another audit. A rejudge
// pays its new jury by this same ordinary rule. The limit holds per jury, not per audit: before the revocation an
// audit may hold two juries that are both paid, the audit jury the lottery drew and the redo jury of a human
// dispute (`audit_sampling.go::runOptimisticAudit` audits a disputed job anyway), and each rejudge adds a jury,
// at most one per judge model the registry revokes. Pinned by
// g8_s14_judge_units_test.go::TestG8S14_UnitsRevealedBeforeTheRevocationStayDueUpToTheJurySize.
func (k Keeper) noteJudgeSeat(ctx context.Context, mid string, vote types.VerdictVote) error {
	if !types.VoteCounts(vote) {
		return nil
	}
	p, err := k.Params.Get(ctx)
	if err != nil {
		return err
	}
	if p.JudgePayMode == types.JudgePayMode_JUDGE_PAY_MODE_OFF {
		return nil
	}
	n, err := k.JudgeSeatUnits.Get(ctx, mid)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	return k.JudgeSeatUnits.Set(ctx, mid, n+1)
}

// TakeJudgeSeats is the judges' side of the emission epoch (emissiontypes.JudgePaySource): the shares
// earned since the last call, one entry per judge in the store's order, and the units forgotten.
//
// A unit whose judge left the registry, or whose payee cannot be read, earns nothing and is forgotten
// with the others: the money it would have drawn stays in JudgeFees. In weighted mode a judge's share
// is its units times its weight (0 to 10000) in the last list posted; without a list nothing is
// earned. With the pay off nothing was counted, and nothing is returned.
func (k Keeper) TakeJudgeSeats(ctx context.Context) ([]emissiontypes.JudgeSeat, error) {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	type unit struct {
		mid string
		n   uint64
	}
	var units []unit
	if err := k.JudgeSeatUnits.Walk(ctx, nil, func(mid string, n uint64) (bool, error) {
		units = append(units, unit{mid, n})
		return false, nil
	}); err != nil {
		return nil, err
	}
	for _, u := range units {
		if err := k.JudgeSeatUnits.Remove(ctx, u.mid); err != nil {
			return nil, err
		}
	}
	period, hasList := uint64(0), false
	if p.JudgePayMode == types.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED {
		got, pErr := k.JudgeWeightsPeriod.Get(ctx)
		switch {
		case pErr == nil:
			period, hasList = got, true
		case !errors.Is(pErr, collections.ErrNotFound):
			return nil, pErr
		}
	}
	now := blockUnix(ctx)
	out := make([]emissiontypes.JudgeSeat, 0, len(units))
	for _, u := range units {
		shares := u.n
		switch p.JudgePayMode {
		case types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE:
		case types.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED:
			if !hasList {
				continue
			}
			w, wErr := k.JudgeWeights.Get(ctx, collections.Join(period, u.mid))
			if wErr != nil {
				continue // absent from the list: weight 0
			}
			shares = u.n * w // units are counts of seats and w <= 10000: no overflow in any epoch
		default:
			continue
		}
		if shares == 0 {
			continue
		}
		m, mErr := k.Miner.Get(ctx, u.mid)
		if mErr != nil {
			continue
		}
		bz, aErr := k.addressCodec.StringToBytes(PayeeOf(m))
		if aErr != nil || len(bz) == 0 {
			continue
		}
		// R272 (3), R273 a: the open phase holds part of a welcomed judge's seat pay as it holds part of a
		// welcomed miner's job pay (held_pay.go), on the judge's minimum (judgeHeldShare). Such a seat is paid
		// through PayJudgeSeat, which holds that part here.
		held := k.judgeHeldShare(p, m, 10000, now) > 0
		out = append(out, emissiontypes.JudgeSeat{Payee: sdk.AccAddress(bz), Shares: shares, MinerId: u.mid, Held: held})
	}
	return out, nil
}

// PayJudgeSeat is the held seat pay of emissiontypes.JudgePaySource: amt, owed to the judge minerID at payee,
// leaves the module account fromModule. The open phase's share of it (judgeHeldShare, at this block) comes to
// this module and is queued as held pay of the judge, owed to PayeeOf(judge), under the rule of every held pay
// (held_pay.go): due after open_phase.held_pay_seconds, lost to the treasury by a cheating conviction
// (forfeitHeldPay). The rest goes to payee. All of it moves in one cache context, or nothing does and the error
// is returned. A judge no longer registered, or a share that reads 0 at this block, is paid in full.
func (k Keeper) PayJudgeSeat(ctx context.Context, fromModule, minerID string, payee sdk.AccAddress, amt uint64) error {
	if amt == 0 {
		return nil
	}
	held := uint64(0)
	var o types.OpenPhaseParams
	m, mErr := k.Miner.Get(ctx, minerID)
	switch {
	case mErr == nil:
		p, err := k.Params.Get(ctx)
		if err != nil {
			return err
		}
		held, o = k.judgeHeldShare(p, m, amt, blockUnix(ctx)), p.OpenPhaseOrZero()
	case !errors.Is(mErr, collections.ErrNotFound):
		return mErr
	}
	cache, write := sdk.UnwrapSDKContext(ctx).CacheContext()
	if rest := amt - held; rest > 0 {
		if err := k.bankKeeper.SendCoinsFromModuleToAccount(cache, fromModule, payee,
			sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(rest)))); err != nil {
			return err
		}
	}
	if held > 0 {
		if err := k.bankKeeper.SendCoinsFromModuleToModule(cache, fromModule, types.ModuleName,
			sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(held)))); err != nil {
			return err
		}
		if err := k.queueHeldPay(cache, minerID, PayeeOf(m), held, o, ""); err != nil {
			return err
		}
	}
	write()
	return nil
}

// G90: the honest primary of an unwound audit.
//
// A sealed jury that finishes voting below the bar unwinds the retention: the client is refunded and
// the miner, until epoch 16, was paid nothing. When the votes that did come say the work was right, the
// miner did the work and the network failed to judge it; it is then paid `unwound_honest_pay_bps` of
// its retained part, from the Reserve, the client being refunded all the same. Half, at the genesis
// value, so that an unwind is never worth as much as an audit concluded.
//
// The conditions, all of them, read on the sealed jury's reveals before its purge: at least
// `effectiveSlashFloor` (audit_min_quorum, or the compiled floor) valid; no invalid; no
// ABSTAIN_ANSWER (a judge saying the answer itself prevents judging); abstentions that do not by
// themselves make the jury miss its bar (R172: valid votes below the bar, valid votes and abstentions at
// it, and nothing is paid, since abstaining would otherwise unwind an audit judged valid and draw on the
// Reserve for free); and a client that is neither the miner's operator nor its payee. The last one stops a cheater paying itself through its own job with
// accomplices left silent; the floor of valid votes and a single honest invalid stop the rest.

// sealedVoteCounts counts a sealed audit jury's revealed votes by kind, on the tally's electorate:
// anchored seats, the primary excluded, registered miners only. `seats` is that electorate's size, the
// one the tally's bar is computed on (antievasion.go::juryTally).
func (k Keeper) sealedVoteCounts(ctx context.Context, jobId, primId string) (valid, invalid, abstain, abstainAnswer, seats int) {
	allowed, ok := k.auditCommitteeAllowed(ctx, jobId)
	if !ok {
		return 0, 0, 0, 0, 0
	}
	for mid := range allowed {
		if has, err := k.Miner.Has(ctx, mid); err == nil && has {
			seats++
		}
	}
	_ = k.VerdictReveals.Walk(ctx, collections.NewPrefixedPairRange[string, string](jobId),
		func(key collections.Pair[string, string], r types.VerdictReveal) (bool, error) {
			mid := key.K2()
			if mid == primId || !allowed[mid] {
				return false, nil
			}
			if has, err := k.Miner.Has(ctx, mid); err != nil || !has {
				return false, nil
			}
			switch r.Vote {
			case types.VerdictVote_VERDICT_VOTE_VALID:
				valid++
			case types.VerdictVote_VERDICT_VOTE_INVALID:
				invalid++
			case types.VerdictVote_VERDICT_VOTE_ABSTAIN:
				abstain++
			case types.VerdictVote_VERDICT_VOTE_ABSTAIN_ANSWER:
				abstainAnswer++
			}
			return false, nil
		})
	return valid, invalid, abstain, abstainAnswer, seats
}

// unwoundHonestDue is what G90 owes the primary of `job` at the unwind of its closed sealed jury, out of
// `held`, its retained part about to be refunded: 0 unless every condition above holds.
func (k Keeper) unwoundHonestDue(ctx context.Context, job *types.Job, miner *types.Miner, held uint64, p types.Params) uint64 {
	if p.UnwoundHonestPayBps == 0 || miner == nil || held == 0 {
		return 0
	}
	if job.Client == miner.Operator || job.Client == PayeeOf(*miner) {
		return 0
	}
	valid, invalid, abstain, abstainAnswer, seats := k.sealedVoteCounts(ctx, job.JobId, job.MinerId)
	if valid < effectiveSlashFloor(p) || invalid > 0 || abstainAnswer > 0 {
		return 0
	}
	if bar := auditRelativeBar(p, seats); valid < bar && valid+abstain >= bar {
		return 0 // the abstentions alone sank the bar (R172)
	}
	return held * p.UnwoundHonestPayBps / 10000 // held <= the 1e13 supply, bps <= 1e4: no overflow
}

// noteUnwoundHonest records a G90 due for the next emission epoch.
func (k Keeper) noteUnwoundHonest(ctx context.Context, minerId string, due uint64) error {
	if due == 0 {
		return nil
	}
	n, err := k.UnwoundHonestDue.Get(ctx, minerId)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	return k.UnwoundHonestDue.Set(ctx, minerId, n+due)
}

// TakeUnwoundDues is the G90 side of the emission epoch (emissiontypes.JudgePaySource): the dues since
// the last call, then forgotten. A miner that left the registry, or whose payee cannot be read, is
// paid nothing, and the Reserve keeps the amount.
func (k Keeper) TakeUnwoundDues(ctx context.Context) ([]emissiontypes.UnwoundDue, error) {
	type due struct {
		mid string
		amt uint64
	}
	var dues []due
	if err := k.UnwoundHonestDue.Walk(ctx, nil, func(mid string, amt uint64) (bool, error) {
		dues = append(dues, due{mid, amt})
		return false, nil
	}); err != nil {
		return nil, err
	}
	out := make([]emissiontypes.UnwoundDue, 0, len(dues))
	for _, d := range dues {
		if err := k.UnwoundHonestDue.Remove(ctx, d.mid); err != nil {
			return nil, err
		}
		m, mErr := k.Miner.Get(ctx, d.mid)
		if mErr != nil || d.amt == 0 {
			continue
		}
		bz, aErr := k.addressCodec.StringToBytes(PayeeOf(m))
		if aErr != nil || len(bz) == 0 {
			continue
		}
		out = append(out, emissiontypes.UnwoundDue{Payee: sdk.AccAddress(bz), Amount: d.amt})
	}
	return out, nil
}

// payJudgeShare sends a job's retained judge share to the emission module and has it counted there,
// in one cache context: the coins and the counter move together or not at all. It returns true when
// the share is still owed (a failed step), and the caller queues the job for a retry, the rule of
// every retained amount (`payRetainedCut`).
func (k Keeper) payJudgeShare(ctx context.Context, jobId string) (retry bool) {
	amt, err := k.HeldJudgeShare.Get(ctx, jobId)
	if errors.Is(err, collections.ErrNotFound) {
		return false
	}
	if err != nil {
		return true
	}
	if amt == 0 {
		_ = k.HeldJudgeShare.Remove(ctx, jobId)
		return false
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cc, write := sdkCtx.CacheContext()
	coins := sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(amt)))
	if sErr := k.bankKeeper.SendCoinsFromModuleToModule(cc, types.ModuleName, emissiontypes.ModuleName, coins); sErr != nil {
		sdkCtx.Logger().Error("judges' share not sent to the emission module -> kept retained and queued for retry",
			"job_id", jobId, "amount", amt, "err", sErr.Error())
		return true
	}
	if aErr := k.emissionKeeper.AddJudgeFees(cc, amt); aErr != nil {
		sdkCtx.Logger().Error("judges' share not counted by the emission module -> kept retained and queued for retry",
			"job_id", jobId, "amount", amt, "err", aErr.Error())
		return true
	}
	write()
	_ = k.HeldJudgeShare.Remove(ctx, jobId)
	return false
}
