package keeper

import (
	"context"
	"errors"
	"math/bits"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The policies retain the callers' different accounting and zero-amount rules.
type minerSlash struct {
	bps, amount, cap uint64
	fixed, bound     bool
	skipZero         bool
	key              string
	pools            *types.Pools
	job              *types.Job
	recordID         string
	record           bool
	recordZero       bool
	refundOwed       uint64
	refundFee        bool
	bestEffort       bool
	reason           string
	refunded         uint64
	emitZero         bool
	burn             bool
	epoch            int64
	// faultHeight is the height of the fault when it has no job (the availability window); a slash
	// with a job reads the job's pool freeze height instead. faultKnown false reaches no queue entry.
	faultHeight int64
	faultKnown  bool
	// cheat marks a cheating sanction: a job judged against the miner (an audit lost, or a re-adjudication
	// lost (AdjudicateDispute), an outlier of a redundant committee, a divergence the authority proved; never
	// ResolveDispute, which restores). It also takes every held entry of the miner
	// (held_pay.go::forfeitHeldPay); no other slash reaches held pay.
	cheat bool
}

// slashMiner is the only stake debit. Staged pools and job records stay in memory
// until the caller's original write point; immediate accounting follows Miner.Set.
//
// Epoch 16: the base is the stake plus the unbonding entries the fault can reach, those queued at or
// after its height (stake_queue.go::liableUnbonding), so a withdrawal does not take a stake out of a
// fault it was already committed to. The slash takes the stake first, then those entries, newest
// first. With no such entry the arithmetic is the one before epoch 16, to the unit.
//
// G120: a cheating sanction (s.cheat) first takes the miner's held pay, all of it, to the treasury, and
// records it beside the slash (note), so that an overturned conviction gives it back. Held entries are never
// in the base, so the slash itself is unchanged by them. G125: it also withdraws the miner's welcome, keyed by
// the job (stake.go::revokeWelcome), which an overturned conviction lifts.
func (k Keeper) slashMiner(ctx context.Context, miner *types.Miner, s minerSlash) error {
	if s.job != nil && !s.faultKnown {
		if fh, err := k.jobPoolFreezeHeight(ctx, s.job.JobId); err == nil {
			s.faultHeight, s.faultKnown = int64(fh), true
		}
	}
	var forfeited uint64
	if s.cheat {
		jobID := ""
		if s.job != nil {
			jobID = s.job.JobId
		}
		f, err := k.forfeitHeldPay(ctx, s.key, jobID, s.pools, s.bestEffort)
		if err != nil {
			return err
		}
		forfeited = f
		// G125: a conviction withdraws the welcome, whatever the slash takes below, and a miner with no
		// stake takes nothing (stake.go::welcomeRevoked).
		if err := k.revokeWelcome(ctx, s.key, jobID); err != nil {
			return err
		}
	}
	liable, queued, err := k.liableUnbonding(ctx, s.key, s.faultHeight, s.faultKnown)
	if err != nil {
		return err
	}
	base, carry := bits.Add64(miner.Stake, queued, 0)
	if carry != 0 {
		return errors.New("slash base overflows uint64")
	}
	amt := s.amount
	if !s.fixed {
		hi, lo := bits.Mul64(base, s.bps)
		if hi >= 10000 {
			return errors.New("slash amount overflows uint64")
		}
		amt, _ = bits.Div64(hi, lo, 10000)
	}
	if s.cap > 0 && amt > s.cap {
		amt = s.cap
	}
	if s.bound && amt > base {
		amt = base
	}
	if s.skipZero && amt == 0 {
		if forfeited > 0 || s.cheat {
			s.note(0, forfeited)
		}
		return nil
	}
	// Never more than the base holds: bps are bounded at 10000 and the one fixed amount is bound, so
	// this only refuses an underflow no valid parameter set reaches.
	amt = min(amt, base)
	fromStake := min(amt, miner.Stake)
	if fromQueue := amt - fromStake; fromQueue > 0 {
		if taken, err := k.takeFromUnbonding(ctx, liable, fromQueue); err != nil {
			return err
		} else if taken != fromQueue {
			return errors.New("slash: the queue held less than its liable sum")
		}
	}
	if err := k.setMinerStake(ctx, s.key, miner, miner.Stake-fromStake); err != nil {
		return err
	}
	if s.burn {
		// EndBlock keeps a failed burn backed by the module balance and continues.
		sdkCtx := sdk.UnwrapSDKContext(ctx)
		if err := k.bankKeeper.BurnCoins(ctx, types.ModuleName,
			sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(amt)))); err != nil {
			sdkCtx.Logger().Error("availability: BurnCoins failed -> not burned (best-effort, module over-collateralised)",
				"miner", s.key, "amount", amt, "epoch", s.epoch, "err", err.Error())
			return nil
		}
		sdkCtx.Logger().Info("availability: miner slashed for missed liveness, amount burned",
			"miner", s.key, "amount", amt, "epoch", s.epoch)
		return nil
	}
	fromBond := uint64(0)
	if amt > 0 && s.job != nil {
		owed := s.refundOwed
		if s.refundFee {
			if retained := k.retainedTotal(ctx, s.job.JobId); s.job.Fee > retained {
				owed = s.job.Fee - retained
			}
		}
		fromBond = k.refundClient(ctx, s.job, owed, amt)
	}
	if s.bestEffort {
		if amt > 0 {
			k.addTreasury(ctx, amt-fromBond)
		}
	} else if s.pools != nil {
		s.pools.Treasury += amt - fromBond
	} else {
		pools, err := k.Pools.Get(ctx)
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return err
		}
		if err != nil {
			pools = types.Pools{}
		}
		pools.Treasury += amt
		if err := k.Pools.Set(ctx, pools); err != nil {
			return err
		}
	}
	s.note(amt, forfeited)
	if s.reason != "" && (s.emitZero || s.refunded+fromBond > 0 || amt > 0) {
		k.emitClawback(ctx, s.job.JobId, s.job.MinerId, amt, s.refunded+fromBond, s.reason)
	}
	return nil
}

// note writes the slash record a successful dispute reverses (restitutionOwed): the stake the slash took and
// the held pay the same conviction forfeited. A conviction that took held pay is recorded even when its slash
// is 0, a miner with no stake; so is every cheating conviction (G125), which withdraws the welcome even when it
// takes nothing: the restitution paths walk these records, and lift the withdrawal from them. Else the record
// rule of the caller holds (recordZero).
func (s minerSlash) note(amt, forfeited uint64) {
	if s.record && (amt > 0 || s.recordZero || forfeited > 0 || s.cheat) {
		s.job.SlashRecords = append(s.job.SlashRecords, types.SlashRecord{MinerId: s.recordID, Amount: amt, HeldPayForfeited: forfeited})
	}
}

// restitutionOwed is what an upheld dispute gives back for one slash record, to the stake of its miner: the
// slash and the held pay the same conviction forfeited (G120), together bounded by the treasury, the bound
// the slash alone had (dispute_restitution_bound_test.go). Since G154 one path calls it,
// msg_server_dispute.go::ResolveDispute, once per job: it refuses a job already resolved.
// msg_server_adjudicate.go::AdjudicateDispute judges an optimistic primary only and restores nothing.
func restitutionOwed(rec types.SlashRecord, treasury uint64) (uint64, error) {
	owed, carry := bits.Add64(rec.Amount, rec.HeldPayForfeited, 0)
	if carry != 0 {
		return 0, errors.New("restitution overflows uint64")
	}
	return min(owed, treasury), nil
}
