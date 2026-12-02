package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The unbonding queue (G57). Stake that leaves a miner, by MsgUnbondStake, by exit or by eviction,
// waits stake.unbonding_seconds of block time in the module before it is paid to the creator. Until
// then it stays slashable for a fault at or below the height it was queued at (slash_miner.go). The queue
// also holds the held pay of the open phase, in entries marked held, under their own rules (held_pay.go).

// enqueueUnbonding queues amt for the miner's creator. limit is the most entries the miner may then
// hold; 0 lifts it (an exit must always be possible, whatever the miner queued before).
func (k Keeper) enqueueUnbonding(ctx context.Context, minerID, recipient string, amt, limit uint64, sp types.StakeParams) (types.UnbondingEntry, error) {
	if amt == 0 {
		return types.UnbondingEntry{}, errors.New("unbonding: amount 0")
	}
	if limit > 0 {
		n, err := k.countUnbonding(ctx, minerID)
		if err != nil {
			return types.UnbondingEntry{}, err
		}
		if n >= limit {
			return types.UnbondingEntry{}, fmt.Errorf("miner %q already holds %d unbonding entries (stake.max_unbonding_entries)", minerID, n)
		}
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	seq, err := k.UnbondingSeq.Next(ctx)
	if err != nil {
		return types.UnbondingEntry{}, err
	}
	e := types.UnbondingEntry{
		Seq:            seq,
		MinerId:        minerID,
		Amount:         amt,
		CreationHeight: sdkCtx.BlockHeight(),
		CompletionTime: sdkCtx.BlockTime().Unix() + int64(sp.UnbondingSeconds), // Validate bounds it at 2^32
		Recipient:      recipient,
	}
	return e, k.putUnbonding(ctx, e)
}

// putUnbonding writes an entry and its indexes: by time, by miner and, for a held entry, the held index
// (held_pay.go::heldAt, newestHeld). With dropUnbonding, it is the only writer of the indexes: an entry whose
// sequence, miner, time or held mark changes leaves through dropUnbonding and comes back through putUnbonding
// (redateUnbonding, keepHeld, queueHeldPay), and a write of the amount alone keeps them (takeFromUnbonding,
// keepHeld). InitGenesis writes the same keys for each imported entry.
func (k Keeper) putUnbonding(ctx context.Context, e types.UnbondingEntry) error {
	if err := k.UnbondingQueue.Set(ctx, e.Seq, e); err != nil {
		return err
	}
	if err := k.UnbondingByTime.Set(ctx, collections.Join(e.CompletionTime, e.Seq)); err != nil {
		return err
	}
	if err := k.UnbondingByMiner.Set(ctx, collections.Join(e.MinerId, e.Seq)); err != nil {
		return err
	}
	if e.Held {
		return k.UnbondingHeld.Set(ctx, collections.Join3(e.MinerId, e.CompletionTime, e.Seq))
	}
	return nil
}

// dropUnbonding removes an entry and its indexes. e is the entry as stored.
func (k Keeper) dropUnbonding(ctx context.Context, e types.UnbondingEntry) error {
	if err := k.UnbondingByTime.Remove(ctx, collections.Join(e.CompletionTime, e.Seq)); err != nil {
		return err
	}
	if err := k.UnbondingByMiner.Remove(ctx, collections.Join(e.MinerId, e.Seq)); err != nil {
		return err
	}
	if e.Held {
		if err := k.UnbondingHeld.Remove(ctx, collections.Join3(e.MinerId, e.CompletionTime, e.Seq)); err != nil {
			return err
		}
	}
	return k.UnbondingQueue.Remove(ctx, e.Seq)
}

// minerUnbonding lists a miner's entries, oldest sequence first.
func (k Keeper) minerUnbonding(ctx context.Context, minerID string) ([]types.UnbondingEntry, error) {
	var out []types.UnbondingEntry
	rng := collections.NewPrefixedPairRange[string, uint64](minerID)
	err := k.UnbondingByMiner.Walk(ctx, rng, func(key collections.Pair[string, uint64]) (bool, error) {
		e, err := k.UnbondingQueue.Get(ctx, key.K2())
		if err != nil {
			return true, err
		}
		out = append(out, e)
		return false, nil
	})
	return out, err
}

// countUnbonding counts a miner's withdrawals, the entries stake.max_unbonding_entries bounds. Held pay does
// not count (held_pay.go): a pay never takes a withdrawal away.
func (k Keeper) countUnbonding(ctx context.Context, minerID string) (uint64, error) {
	es, err := k.minerUnbonding(ctx, minerID)
	var n uint64
	for _, e := range es {
		if !e.Held {
			n++
		}
	}
	return n, err
}

// liableUnbonding is the part of the queue a fault at faultHeight can reach: the entries queued at or
// after it, newest first (the order a slash takes them in). A fault of unknown height reaches none:
// the slash then weighs the stake alone, as before epoch 16. Held pay is never part of it: only a
// cheating sanction takes it, whole (held_pay.go::forfeitHeldPay).
func (k Keeper) liableUnbonding(ctx context.Context, minerID string, faultHeight int64, known bool) ([]types.UnbondingEntry, uint64, error) {
	if !known {
		return nil, 0, nil
	}
	es, err := k.minerUnbonding(ctx, minerID)
	if err != nil {
		return nil, 0, err
	}
	var liable []types.UnbondingEntry
	var sum uint64
	for i := len(es) - 1; i >= 0; i-- {
		if es[i].Held {
			continue
		}
		if es[i].CreationHeight >= faultHeight {
			liable = append(liable, es[i])
			if sum+es[i].Amount < sum {
				return nil, 0, errors.New("unbonding: liable sum overflows uint64")
			}
			sum += es[i].Amount
		}
	}
	return liable, sum, nil
}

// takeFromUnbonding debits amt from the liable entries, newest first. An entry taken whole leaves
// the queue. It returns what it took, never more than the entries hold.
func (k Keeper) takeFromUnbonding(ctx context.Context, liable []types.UnbondingEntry, amt uint64) (uint64, error) {
	var taken uint64
	for _, e := range liable {
		if amt == 0 {
			break
		}
		d := min(e.Amount, amt)
		e.Amount -= d
		amt -= d
		taken += d
		if e.Amount == 0 {
			if err := k.dropUnbonding(ctx, e); err != nil {
				return taken, err
			}
		} else if err := k.UnbondingQueue.Set(ctx, e.Seq, e); err != nil { // the amount alone changes: the indexes stand
			return taken, err
		}
	}
	return taken, nil
}

// unbondingObligationRetrySeconds is how long a due entry kept by an obligation waits before it is looked
// at again, so that a kept entry is read once per interval, not once per block.
const unbondingObligationRetrySeconds = 3600

// unbondingMaxPerBlock bounds the due entries one end block handles, as jobExpiryMaxPerBlock bounds the
// expiries: the rest stays due, in the order of the time index, for the next block.
const unbondingMaxPerBlock = 200

// redateUnbonding moves an entry to a new completion time, its indexes with it.
func (k Keeper) redateUnbonding(ctx context.Context, e types.UnbondingEntry, at int64) error {
	if err := k.dropUnbonding(ctx, e); err != nil {
		return err
	}
	e.CompletionTime = at
	return k.putUnbonding(ctx, e)
}

// matureUnbonding pays the entries whose completion time has come, at most unbondingMaxPerBlock of them, the
// earliest first. A withdrawal whose send fails is tried again at the next block (never a silent
// confiscation), moved behind the entries already due so that it never holds a place ahead of them; a held
// entry whose recipient cannot take it ends in the module (held_pay.go::rerouteHeld) instead of being tried
// at every block. The end blocker goes on.
//
// An entry is not paid while an open obligation of its miner can still reach it: an audit has no bound on
// its length, and the queue protects a fault only for as long as the entry stays in it. A slash for a job
// reaches the entries queued at or after the job's freeze (liableUnbonding), so an entry is held only by an
// obligation on a job frozen at or below its creation height; an obligation on a later job could take
// nothing of it, and keeping it would only lock the stake of a miner that works. An entry so kept is moved
// forward by unbondingObligationRetrySeconds and stays liable to the slash.
//
// A held entry (held_pay.go) waits for every open work obligation of its miner, whatever the job's height, since a
// cheating sanction takes held pay whatever its height; it also waits while the params cannot be read (rule of
// zero). It does not wait for a seat on an unresolved audit (clause (b) of obligationFreezeFloor): a vote seizes
// nothing, no caller of held_pay.go::forfeitHeldPay names a juror (R279 b), and a judge seated without end would
// otherwise never be paid its held seat pay. A withdrawal still waits for the seats. A kept held entry goes to the next whole hour, joined to the held entry its miner already holds there,
// whatever the block that kept it (held_pay.go::keepHeld). Once free it goes to the stake (matureHeldIntoStake) or
// to its recipient.
//
// The obligations of every miner with a due entry are read in one pass over the held fees, the audit seats
// and the live jobs (obligationFreezeFloors), whatever the number of due entries and the length of the history. A store error holds every due
// entry (fail closed).
func (k Keeper) matureUnbonding(ctx context.Context) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	now := sdkCtx.BlockTime().Unix()
	var due []uint64
	rng := new(collections.Range[collections.Pair[int64, uint64]]).EndInclusive(collections.Join(now, ^uint64(0)))
	if err := k.UnbondingByTime.Walk(ctx, rng, func(key collections.Pair[int64, uint64]) (bool, error) {
		due = append(due, key.K2())
		return len(due) >= unbondingMaxPerBlock, nil
	}); err != nil {
		return err
	}
	if len(due) == 0 {
		return nil
	}
	entries := make([]types.UnbondingEntry, 0, len(due))
	miners := map[string]bool{}
	for _, seq := range due {
		e, err := k.UnbondingQueue.Get(ctx, seq)
		if err != nil {
			return err
		}
		entries = append(entries, e)
		miners[e.MinerId] = true
	}
	floor, workFloor, fErr := k.obligationFreezeFloors(ctx, miners)
	p, pErr := k.Params.Get(ctx)
	// unpaid handles an entry its recipient cannot take: a held entry ends in the module; a withdrawal is tried
	// again at the next block, behind every entry already due, so that failing entries never fill the
	// unbondingMaxPerBlock places of every block ahead of entries that can be paid.
	unpaid := func(e types.UnbondingEntry, cause error) error {
		if e.Held {
			return k.rerouteHeld(ctx, e, now, cause)
		}
		return k.redateUnbonding(ctx, e, now+1)
	}
	for _, e := range entries {
		seq := e.Seq
		lowest, obligated := floor[e.MinerId]
		_, workObligated := workFloor[e.MinerId]
		if wait := fErr != nil || (e.Held && (pErr != nil || workObligated)) || (!e.Held && obligated && lowest <= e.CreationHeight); wait {
			next := now + unbondingObligationRetrySeconds
			if e.Held {
				t, err := k.keepHeld(ctx, e, now)
				if err != nil {
					return err
				}
				next = t.CompletionTime
			} else if err := k.redateUnbonding(ctx, e, next); err != nil {
				return err
			}
			sdkCtx.EventManager().EmitEvent(sdk.NewEvent("stake_unbonding_held",
				sdk.NewAttribute("miner_id", e.MinerId),
				sdk.NewAttribute("seq", fmt.Sprint(e.Seq)),
				sdk.NewAttribute("next_check", fmt.Sprint(next))))
			continue
		}
		if e.Held && k.matureHeldIntoStake(ctx, e, p.OpenPhaseOrZero()) {
			continue
		}
		to, aErr := k.addressCodec.StringToBytes(e.Recipient)
		if aErr != nil {
			sdkCtx.Logger().Error("unbonding: recipient unreadable", "seq", seq, "miner_id", e.MinerId, "err", aErr.Error())
			if err := unpaid(e, aErr); err != nil {
				return err
			}
			continue
		}
		coins := sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(e.Amount)))
		// A cached context: a failed send must leave no partial write behind before the entry is handled.
		cache, write := sdkCtx.CacheContext()
		if sErr := k.bankKeeper.SendCoinsFromModuleToAccount(cache, types.ModuleName, sdk.AccAddress(to), coins); sErr != nil {
			sdkCtx.Logger().Error("unbonding: payment failed", "seq", seq, "miner_id", e.MinerId, "err", sErr.Error())
			if err := unpaid(e, sErr); err != nil {
				return err
			}
			continue
		}
		write()
		if err := k.dropUnbonding(ctx, e); err != nil {
			return err
		}
		event := "stake_unbonded"
		if e.Held {
			event = "held_pay_paid"
		}
		sdkCtx.EventManager().EmitEvent(sdk.NewEvent(event,
			sdk.NewAttribute("miner_id", e.MinerId),
			sdk.NewAttribute("recipient", e.Recipient),
			sdk.NewAttribute("amount_udndr", math.NewIntFromUint64(e.Amount).String())))
	}
	return nil
}

// UnbondingTotal is what the queue holds, the term the module balance identity adds to the stakes.
func (k Keeper) UnbondingTotal(ctx context.Context) (uint64, error) {
	var sum uint64
	err := k.UnbondingQueue.Walk(ctx, nil, func(_ uint64, e types.UnbondingEntry) (bool, error) {
		sum += e.Amount
		return false, nil
	})
	return sum, err
}

// obligationFreezeFloor is, for each of the given miners that holds an open obligation, the lowest pool
// freeze height among the jobs it is obligated on: a slash for one of them reaches the entries queued at or
// after that height. The obligations are those of miner_vitality.go::hasOpenObligation, read for all the
// miners in one pass over the held fees, the audit seats and the live jobs (G99: job_live.go::jobIsLive holds
// every job (c) and (d) can name, so a finished job costs this end-blocker pass nothing):
//   - (a) a held fee on a job it is the primary of;
//   - (b) a seat on an unresolved audit committee, while it can still vote (eligibleAsJuror); the height is
//     that of the audited job;
//   - (c) the primary of a disputed, unresolved job;
//   - (d) a member of the anchored work committee that answered a job neither paid, refunded nor resolved.
//     A job without a work anchor is checked for its primary only: since epoch 16 every derivable job is
//     anchored, and a fresh genesis is mandatory at this epoch.
//
// A job whose freeze height cannot be read counts at 0, the height that reaches every entry (fail closed).
func (k Keeper) obligationFreezeFloor(ctx context.Context, miners map[string]bool) (map[string]int64, error) {
	out, _, err := k.obligationFreezeFloors(ctx, miners)
	return out, err
}

// obligationFreezeFloors is obligationFreezeFloor, and beside it the same floor without the audit seats, clause
// (b): the work obligations (a), (c) and (d), the only ones that can end in a cheating conviction. A held entry
// waits for those alone (matureUnbonding, R279 b).
func (k Keeper) obligationFreezeFloors(ctx context.Context, miners map[string]bool) (all, work map[string]int64, err error) {
	all, work = map[string]int64{}, map[string]int64{}
	lower := func(out map[string]int64, minerID string, f int64) {
		if cur, ok := out[minerID]; !ok || f < cur {
			out[minerID] = f
		}
	}
	noteAs := func(minerID, jobID string, seat bool) {
		var f int64
		if h, err := k.JobPoolFreezeHeight.Get(ctx, jobID); err == nil {
			f = int64(h)
		}
		lower(all, minerID, f)
		if !seat {
			lower(work, minerID, f)
		}
	}
	note := func(minerID, jobID string) { noteAs(minerID, jobID, false) }
	if err := k.HeldFee.Walk(ctx, nil, func(jobID string, _ uint64) (bool, error) {
		if job, err := k.Job.Get(ctx, jobID); err == nil && miners[job.MinerId] {
			note(job.MinerId, jobID)
		}
		return false, nil
	}); err != nil {
		return nil, nil, err
	}
	h := uint64(sdk.UnwrapSDKContext(ctx).BlockHeight())
	if err := k.AuditCommittee.Walk(ctx, nil, func(key, members string) (bool, error) {
		base := baseJobIdFromCommitteeKey(key)
		if job, err := k.Job.Get(ctx, base); err == nil && jobIsResolved(job.State) {
			return false, nil // audit closed: this seat holds nothing any more
		}
		for _, mid := range strings.Split(members, ",") {
			if miners[mid] && k.eligibleAsJuror(ctx, mid, h) {
				noteAs(mid, base, true)
			}
		}
		return false, nil
	}); err != nil {
		return nil, nil, err
	}
	if err := k.walkLiveJobs(ctx, func(jobID string, job types.Job) (bool, error) {
		if miners[job.MinerId] && jobIsDisputed(job.State) && !jobIsResolved(job.State) {
			note(job.MinerId, jobID)
		}
		if jobIsPaid(job.State) || jobEscrowReturned(job.State) || jobIsResolved(job.State) {
			return false, nil
		}
		var members []string
		if raw, err := k.WorkCommittee.Get(ctx, jobID); err == nil && raw != "" {
			if raw != emptyWorkCommittee {
				members = strings.Split(raw, ",")
			}
		} else if job.MinerId != "" {
			members = []string{job.MinerId}
		}
		for _, mid := range members {
			if !miners[mid] {
				continue
			}
			if has, err := k.Commit.Has(ctx, jobID+"__"+mid); err != nil || has {
				note(mid, jobID)
			}
		}
		return false, nil
	}); err != nil {
		return nil, nil, err
	}
	return all, work, nil
}

// moduleStakeHoldings is what the module holds for stake: every miner's stake plus the queue. A test
// helper and a reading for audits; nothing on the consensus path depends on it.
func (k Keeper) moduleStakeHoldings(ctx context.Context) (uint64, error) {
	var sum uint64
	if err := k.Miner.Walk(ctx, nil, func(_ string, m types.Miner) (bool, error) {
		sum += m.Stake
		return false, nil
	}); err != nil {
		return 0, err
	}
	q, err := k.UnbondingTotal(ctx)
	return sum + q, err
}
