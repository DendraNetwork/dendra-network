package keeper

import (
	"context"
	"errors"
	"fmt"
	"math/bits"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The held pay of the open phase (G120; R164, R189).
//
// During the open phase a miner whose own stake is below min_stake has little or nothing a slash could
// take, so part of its pay is held instead: open_phase.held_pay_bps of each job pay (stake.go::heldPayShare)
// waits open_phase.held_pay_seconds in the unbonding queue, as an entry marked held (stake_queue.go). The
// coins stay in the module, so UnbondingTotal and the module balance identity count them like any queued
// stake. Then:
//   - a cheating sanction (a slash with minerSlash.cheat: an audit lost, or a re-adjudication lost
//     (AdjudicateDispute), an outlier of a redundant committee, a divergence the authority proved) takes
//     every held entry of the miner to the treasury, whatever its height (forfeitHeldPay). ResolveDispute, the
//     authority's gesture, never convicts: it restores (R114, restitution by the authority at launch), and
//     sanctioning the guilty party that way is the increment 3 its own comment names;
//   - no other slash reaches a held entry: liableUnbonding leaves them out, so the ordinary slash and the
//     absence slash weigh and take what they took before (R164: an absence never takes held pay);
//   - once due, matureUnbonding waits while the miner holds any open obligation, since a sanction could still
//     take the entry, then adds it to the stake while open_phase.held_pay_to_stake is set and the miner is
//     still registered (matureHeldIntoStake), or pays it to its recipient, the payee the pay was held from;
//   - a held entry never counts against stake.max_unbonding_entries (countUnbonding): a pay never takes a
//     withdrawal away. Its own number is bounded instead: a pay joins the miner's held entry that completes in
//     the same slice of the hold (heldPayBuckets, queueHeldPay), and the kept ones are joined (keepHeld);
//   - a held entry is owed to a payee CreateMiner and UpdateMiner hold to payeeAccount, never a module
//     account; one its recipient still cannot take at maturity ends in the module (rerouteHeld);
//   - the restitution of an overturned conviction gives the forfeited held pay back with the slash
//     (slash_miner.go::restitutionOwed).

// payMinerShare is the one function every job payment to a miner goes through: Payout, SettlePay,
// SettleSemantic in both modes and releaseHeld. It sends `pay` minus the open phase's share to `to`, the
// miner's payee as the site decoded it, from the module, or from the account `from` when it is set (SettlePay
// pays out of the client's wallet, and the share then moves from that wallet into the module), and queues the
// share as a held entry owed to PayeeOf(miner). Both moves happen in one cached context: either the payee is
// paid and the share queued, or nothing moved and the error is returned, which each site handles as it
// handled a failed send.
func (k Keeper) payMinerShare(ctx context.Context, p types.Params, miner types.Miner, to, from sdk.AccAddress, pay uint64, jobID string) error {
	held := k.heldPayShare(p, miner, pay, blockUnix(ctx))
	cache, write := sdk.UnwrapSDKContext(ctx).CacheContext()
	paid := sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(pay-held)))
	var err error
	if from == nil {
		err = k.bankKeeper.SendCoinsFromModuleToAccount(cache, types.ModuleName, to, paid)
	} else {
		err = k.bankKeeper.SendCoins(cache, from, to, paid)
	}
	if err != nil {
		return err
	}
	if held > 0 {
		if from != nil {
			if err := k.bankKeeper.SendCoinsFromAccountToModule(cache, from, types.ModuleName,
				sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(held)))); err != nil {
				return err
			}
		}
		if err := k.queueHeldPay(cache, miner.MinerId, PayeeOf(miner), held, p.OpenPhaseOrZero(), jobID); err != nil {
			return err
		}
	}
	write()
	return nil
}

// heldPayBuckets bounds the held entries of one miner (the review of G120: the queue walks of a slash, a
// forfeit and a withdrawal read every entry of the miner, and stake.max_unbonding_entries bounds only the
// withdrawals). The hold is cut into slices of heldPaySlice seconds, and a pay joins the miner's held entry that
// completes in the same slice (queueHeldPay), so the entries still to come fall in at most heldPayBuckets + 2
// slices, whatever the number of pays; the entries an obligation keeps wait for the next whole hour, one entry
// per hour whatever the block that keeps them (keepHeld), at most three more.
const heldPayBuckets = 48

// heldPaySlice is the width of a slice: held_pay_seconds / heldPayBuckets rounded up, never under
// unbondingObligationRetrySeconds, so that at most two slices complete within an hour.
func heldPaySlice(hold uint64) int64 {
	return max(int64((hold+heldPayBuckets-1)/heldPayBuckets), unbondingObligationRetrySeconds) // hold <= 2^32 (Validate)
}

// queueHeldPay queues amt as held pay owed to recipient, due open_phase.held_pay_seconds after this block. No
// entry limit applies, a pay is never refused: when the miner's newest held entry completes in the same slice
// (heldPaySlice), the pay joins it instead of adding an entry. The joined entry then completes at the later of
// the two times, never before this pay's own, and is owed to this pay's recipient, the payee the creator named
// last (only the creator can name one, msg_server_miner.go::UpdateMiner).
func (k Keeper) queueHeldPay(ctx context.Context, minerID, recipient string, amt uint64, o types.OpenPhaseParams, jobID string) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	due := sdkCtx.BlockTime().Unix() + int64(o.HeldPaySeconds) // Validate bounds it at 2^32
	slice := heldPaySlice(o.HeldPaySeconds)
	last, found, err := k.newestHeld(ctx, minerID)
	if err != nil {
		return err
	}
	var e types.UnbondingEntry
	if found && last.CompletionTime/slice == due/slice {
		sum, carry := bits.Add64(last.Amount, amt, 0)
		if carry != 0 {
			return errors.New("held pay: the joined entry overflows uint64")
		}
		if err := k.dropUnbonding(ctx, last); err != nil {
			return err
		}
		e = last
		e.Amount, e.Recipient, e.CompletionTime = sum, recipient, max(last.CompletionTime, due)
	} else {
		seq, err := k.UnbondingSeq.Next(ctx)
		if err != nil {
			return err
		}
		e = types.UnbondingEntry{
			Seq:            seq,
			MinerId:        minerID,
			Amount:         amt,
			CreationHeight: sdkCtx.BlockHeight(),
			CompletionTime: due,
			Recipient:      recipient,
			Held:           true,
		}
	}
	if err := k.putUnbonding(ctx, e); err != nil {
		return err
	}
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent("held_pay_queued",
		sdk.NewAttribute("miner_id", minerID),
		sdk.NewAttribute("job_id", jobID),
		sdk.NewAttribute("amount_udndr", math.NewIntFromUint64(amt).String()),
		sdk.NewAttribute("seq", fmt.Sprint(e.Seq)),
		sdk.NewAttribute("completion_time", fmt.Sprint(e.CompletionTime))))
	return nil
}

// newestHeld is the miner's held entry of the highest sequence: the one its last pay queued or joined, since a
// join keeps the sequence of the entry it joins and only a new entry draws a higher one. It reads the keys of the
// miner's held entries in the held index (stake_queue.go::putUnbonding), then that one entry, never the miner's
// withdrawals and exits: its cost is that of its held entries, heldPayBuckets + 2 slices and the kept ones
// (keepHeld), whatever else the miner queued. An entry not held is never taken for it, so that a pay joins held pay
// alone.
func (k Keeper) newestHeld(ctx context.Context, minerID string) (types.UnbondingEntry, bool, error) {
	var newest uint64
	seen := false
	rng := collections.NewPrefixedTripleRange[string, int64, uint64](minerID)
	if err := k.UnbondingHeld.Walk(ctx, rng, func(key collections.Triple[string, int64, uint64]) (bool, error) {
		newest, seen = max(newest, key.K3()), true
		return false, nil
	}); err != nil || !seen {
		return types.UnbondingEntry{}, false, err
	}
	e, err := k.UnbondingQueue.Get(ctx, newest)
	if err != nil {
		return types.UnbondingEntry{}, false, err
	}
	return e, e.Held, nil
}

// keepHeld moves a due held entry an obligation keeps to the next whole hour and joins it to the held entry its
// miner already holds there (heldAt), whatever the block that put it there: the end blocker may need several
// blocks for the entries due at one time (unbondingMaxPerBlock), and a miner obligated for long still holds one
// kept entry per whole hour, never one per slice that came due. The joined entry is its newer part, the one of
// the higher sequence, grown by the other: it is owed to the payee of the latest pay it holds, as queueHeldPay
// owes a joined entry to the payee the creator named last (a pay joins only the miner's newest held entry, and
// only a new entry draws a higher sequence). It completes at the whole hour, after the time of each part. Two
// parts whose sum passes uint64 (out of reach of the supply) are not joined: the entry waits apart.
func (k Keeper) keepHeld(ctx context.Context, e types.UnbondingEntry, now int64) (types.UnbondingEntry, error) {
	at := (now/unbondingObligationRetrySeconds + 1) * unbondingObligationRetrySeconds
	t, found, err := k.heldAt(ctx, e.MinerId, at)
	if err != nil {
		return e, err
	}
	sum, carry := bits.Add64(t.Amount, e.Amount, 0)
	if !found || carry != 0 {
		if err := k.redateUnbonding(ctx, e, at); err != nil {
			return e, err
		}
		e.CompletionTime = at
		return e, nil
	}
	if err := k.dropUnbonding(ctx, e); err != nil {
		return e, err
	}
	if e.Seq < t.Seq {
		t.Amount = sum
		return t, k.UnbondingQueue.Set(ctx, t.Seq, t) // same sequence, time and miner: the indexes stand
	}
	if err := k.dropUnbonding(ctx, t); err != nil {
		return e, err
	}
	e.Amount, e.CompletionTime = sum, at
	return e, k.putUnbonding(ctx, e)
}

// heldAt is the held entry of the miner that completes at `at`, if any, the lowest sequence first. It reads the held
// index (stake_queue.go::putUnbonding) at (miner, at) alone, never the miner's other entries: its cost is that of the
// miner's held entries at `at`, one in the ordinary case since keepHeld joins them (two whose sum would pass uint64
// stay apart), whatever the withdrawals and exits the miner queued, which nothing bounds (an exit queues with no
// limit, stake_queue.go::enqueueUnbonding). An entry not held is passed over, so that a kept entry joins held pay
// alone.
func (k Keeper) heldAt(ctx context.Context, minerID string, at int64) (types.UnbondingEntry, bool, error) {
	var out types.UnbondingEntry
	found := false
	rng := collections.NewSuperPrefixedTripleRange[string, int64, uint64](minerID, at)
	err := k.UnbondingHeld.Walk(ctx, rng, func(key collections.Triple[string, int64, uint64]) (bool, error) {
		e, err := k.UnbondingQueue.Get(ctx, key.K3())
		if err != nil {
			return true, err
		}
		if e.Held {
			out, found = e, true
			return true, nil
		}
		return false, nil
	})
	return out, found, err
}

// rerouteHeld ends a due held entry its recipient cannot take (an address this chain cannot read, or a
// transfer the bank refuses, as x/bank refuses a blocked module account) in the stake of its miner while the
// miner is registered, else in the treasury, instead of keeping it: a kept entry would be due again, and tried
// again, at every block. The coins never leave the module, only the account that counts them moves. A store
// error moves the entry to the next hour instead (redateUnbonding), never a silent loss.
func (k Keeper) rerouteHeld(ctx context.Context, e types.UnbondingEntry, now int64, cause error) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	cache, write := sdkCtx.CacheContext()
	to, err := k.endHeldInModule(cache, e)
	if err != nil {
		sdkCtx.Logger().Error("held pay: reroute failed, entry moved to the next hour", "seq", e.Seq, "miner_id", e.MinerId, "err", err.Error())
		return k.redateUnbonding(ctx, e, now+unbondingObligationRetrySeconds)
	}
	write()
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent("held_pay_rerouted",
		sdk.NewAttribute("miner_id", e.MinerId),
		sdk.NewAttribute("recipient", e.Recipient),
		sdk.NewAttribute("amount_udndr", math.NewIntFromUint64(e.Amount).String()),
		sdk.NewAttribute("to", to),
		sdk.NewAttribute("cause", cause.Error())))
	return nil
}

// endHeldInModule removes a held entry and counts its amount in the miner's stake, or in the stored treasury
// when the miner left. It says which.
func (k Keeper) endHeldInModule(ctx context.Context, e types.UnbondingEntry) (string, error) {
	if err := k.dropUnbonding(ctx, e); err != nil {
		return "", err
	}
	m, err := k.Miner.Get(ctx, e.MinerId)
	switch {
	case err == nil:
		return "stake", k.creditStake(ctx, e.MinerId, &m, e.Amount)
	case errors.Is(err, collections.ErrNotFound):
		pools, pErr := k.Pools.Get(ctx)
		if pErr != nil && !errors.Is(pErr, collections.ErrNotFound) {
			return "", pErr
		}
		if pErr != nil {
			pools = types.Pools{}
		}
		sum, carry := bits.Add64(pools.Treasury, e.Amount, 0)
		if carry != 0 {
			return "", errors.New("held pay: the treasury overflows uint64")
		}
		pools.Treasury = sum
		return "treasury", k.Pools.Set(ctx, pools)
	default:
		return "", err
	}
}

// forfeitHeldPay takes every held entry of a miner, whatever its height, to the treasury: the part of a
// cheating sanction its held pay answers for. The treasury is credited as slashMiner credits its own amount:
// at once when the caller is best-effort, in the pools the caller staged when it staged them, else in the
// stored pools. It returns what it took.
func (k Keeper) forfeitHeldPay(ctx context.Context, minerID, jobID string, pools *types.Pools, bestEffort bool) (uint64, error) {
	if minerID == "" {
		return 0, nil
	}
	es, err := k.minerUnbonding(ctx, minerID)
	if err != nil {
		return 0, err
	}
	var held []types.UnbondingEntry
	var sum uint64
	for _, e := range es {
		if !e.Held {
			continue
		}
		s, carry := bits.Add64(sum, e.Amount, 0)
		if carry != 0 {
			return 0, errors.New("held pay: the forfeited sum overflows uint64")
		}
		held, sum = append(held, e), s
	}
	if sum == 0 {
		return 0, nil
	}
	for _, e := range held {
		if err := k.dropUnbonding(ctx, e); err != nil {
			return 0, err
		}
	}
	switch {
	case bestEffort:
		k.addTreasury(ctx, sum)
	case pools != nil:
		pools.Treasury += sum
	default:
		stored, err := k.Pools.Get(ctx)
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return 0, err
		}
		if err != nil {
			stored = types.Pools{}
		}
		stored.Treasury += sum
		if err := k.Pools.Set(ctx, stored); err != nil {
			return 0, err
		}
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("held_pay_forfeited",
		sdk.NewAttribute("miner_id", minerID),
		sdk.NewAttribute("job_id", jobID),
		sdk.NewAttribute("amount_udndr", math.NewIntFromUint64(sum).String())))
	return sum, nil
}

// matureHeldIntoStake ends a due held entry in the stake of its miner while open_phase.held_pay_to_stake is set
// and the miner is still registered: the coins are already in the module, only the account moves, through
// creditStake (the single writer of the stake). It returns false when the entry is to be paid to its recipient
// instead: the switch is off, or the miner left. A miner that cannot be read, or a credit that fails, keeps
// the entry for the next block (true, nothing moved): never a silent loss, never an end block that aborts.
func (k Keeper) matureHeldIntoStake(ctx context.Context, e types.UnbondingEntry, o types.OpenPhaseParams) bool {
	if !o.HeldPayToStake {
		return false
	}
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	m, err := k.Miner.Get(ctx, e.MinerId)
	if errors.Is(err, collections.ErrNotFound) {
		return false
	}
	if err != nil {
		sdkCtx.Logger().Error("held pay: miner unreadable, entry kept", "seq", e.Seq, "miner_id", e.MinerId, "err", err.Error())
		return true
	}
	cache, write := sdkCtx.CacheContext()
	if err := k.creditStake(cache, e.MinerId, &m, e.Amount); err != nil {
		sdkCtx.Logger().Error("held pay: stake credit failed, entry kept", "seq", e.Seq, "miner_id", e.MinerId, "err", err.Error())
		return true
	}
	if err := k.dropUnbonding(cache, e); err != nil {
		sdkCtx.Logger().Error("held pay: entry could not be removed, kept", "seq", e.Seq, "miner_id", e.MinerId, "err", err.Error())
		return true
	}
	write()
	sdkCtx.EventManager().EmitEvent(sdk.NewEvent("held_pay_staked",
		sdk.NewAttribute("miner_id", e.MinerId),
		sdk.NewAttribute("amount_udndr", math.NewIntFromUint64(e.Amount).String()),
		sdk.NewAttribute("stake_udndr", math.NewIntFromUint64(m.Stake).String())))
	return true
}
