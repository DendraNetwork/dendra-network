package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// PresenceSource is what x/jobs gives x/emission for GPU presence (G57, docs/ECONOMIE-MAINNET.md §5):
// who earned it over an epoch, with the own stake that counts, and where each miner is paid. The rate,
// the cap, the decay and the exclusion of the project's pockets stay with x/emission.
type PresenceSource struct {
	k Keeper
}

var (
	_ emissiontypes.PresenceSource = PresenceSource{}
	_ emissiontypes.PayeeResolver  = PresenceSource{}
)

// NewPresenceSource wraps the keeper for x/emission.
func NewPresenceSource(k Keeper) PresenceSource { return PresenceSource{k: k} }

// GPUPresence lists, for the blocks (fromHeight, toHeight], every miner that:
//   - with presence_prorata on (R169), passed availability challenges in the window: it is paid in
//     proportion, min(1, passed / (challenges of the window - forgiven_checks)), sent as PassedPpm. The
//     challenges of the window are those rolled in [fromHeight, toHeight) (windowChallenges), whatever its
//     length; the count is that of this window only, dated by the emission epoch that opened it
//     (notePresenceCheck), so a window x/emission closed without paying leaves nothing behind.
//     Off, it answered the availability challenge at toHeight (minerPresentAt) and is paid in full;
//   - worked in the window: a commit anchored, or a verdict given, at or after fromHeight. The smallest job
//     a commit counts for is the job minimum of x/jobs, which no job below can open under;
//   - held at least the required stake all along: its low-water mark over the window
//     (noteStakeChange) is the stake that counts;
//   - holds a valid card when card_proof.required_for_presence is on.
//
// A miner the open phase welcomes on the stake that counts (stake.go::openPhaseWelcomes: during the phase,
// that stake below min_stake) counts for open_phase.presence_floor_stake_udndr, whatever it staked (0: it
// earns nothing), which bounds the presence paid without a stake. A conviction withdraws that floor, and a
// miner that never entered the welcome through the registration cap never gets it: the miner counts for the
// smaller of the floor and its own stake (stake.go::welcomeWithheld).
//
// The address is the miner's creator, the account its id derives from; PayeeOf then names where it is
// paid. x/emission calls this once per epoch, from its BeginBlock (x/emission/module/module.go), before
// the block's transactions, and the call closes the window: each miner's low-water mark restarts at
// toHeight on the stake it holds. The work of the block toHeight itself is delivered after the call, so it
// belongs to the next window, which counts work from its fromHeight on (workedSince). A window wider than (from, to]
// gives a smaller mark, which pays less, never more. The count of challenges passed restarts with the mark.
//
// A miner whose mark starts after fromHeight (registered in the window) counts, with the prorata on, from
// its first complete challenge (msg_server_prove_availability.go), over the challenges of the whole window,
// so a late arrival earns the part of the window it proved and no more. With the prorata off, such a miner
// counts for nothing in this window, since a single challenge at the end would pay it the whole window. A
// miner without a mark counts for nothing: rule of zero.
func (s PresenceSource) GPUPresence(ctx context.Context, fromHeight, toHeight uint64) ([]emissiontypes.GPUPresence, error) {
	k := s.k
	p, err := k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}
	pr := p.PresenceProrataOrZero()
	var denom uint64
	if pr.Enabled {
		// No challenge cadence, no measure: nothing paid rather than a guess. Validate refuses the prorata
		// without one; this covers a state written before that check.
		if p.AvailEpochBlocks == 0 {
			return nil, errors.New("presence_prorata is on and avail_epoch_blocks is 0: no challenge measures the window")
		}
		// At least 1: a window with no more challenges than it forgives pays a miner that passed one of them.
		denom = 1
		if n := windowChallenges(fromHeight, toHeight, p.AvailEpochBlocks); n > pr.ForgivenChecks {
			denom = n - pr.ForgivenChecks
		}
	}
	now := blockUnix(ctx)
	required := requiredStake(p, now)
	floor := p.OpenPhaseOrZero().PresenceFloorStakeUdndr
	needCard := p.CardProofOrZero().RequiredForPresence

	type row struct {
		key string
		m   types.Miner
	}
	var miners []row
	if err := k.Miner.Walk(ctx, nil, func(key string, m types.Miner) (bool, error) {
		miners = append(miners, row{key, m})
		return false, nil
	}); err != nil {
		return nil, err
	}

	var out []emissiontypes.GPUPresence
	for _, r := range miners {
		own := uint64(0)
		covered := false
		rec, gErr := k.StakeLow.Get(ctx, r.key)
		switch {
		case gErr == nil && (pr.Enabled || rec.SinceHeight <= int64(fromHeight)):
			own, covered = min(rec.Low, r.m.Stake), true
		case gErr != nil && !errors.Is(gErr, collections.ErrNotFound):
			return nil, gErr
		}
		count, cErr := k.PresenceChecksPassed.Get(ctx, r.key)
		if cErr != nil && !errors.Is(cErr, collections.ErrNotFound) {
			return nil, cErr
		}
		var passed uint64
		if count.Window == fromHeight {
			passed = count.Passed // counted in this window; a count of an earlier one is worth nothing
		}
		// Close the window: the next one starts here, on the stake held now, with no challenge passed yet.
		if err := k.StakeLow.Set(ctx, r.key, types.StakeLow{SinceHeight: int64(toHeight), Low: r.m.Stake}); err != nil {
			return nil, err
		}
		if err := k.PresenceChecksPassed.Remove(ctx, r.key); err != nil {
			return nil, err
		}
		if !covered {
			continue // no mark, or registered in the window with the prorata off: nothing for this window
		}

		// Welcomed by the open phase on the stake that counts (below min_stake during the phase), the miner
		// counts for the floor, bounded presence without stake (0: none). Otherwise that stake must reach the
		// required stake. A miner whose welcome a conviction withdrew, or that never entered it through the
		// registration cap (stake.go::welcomeWithheld), counts for the smaller of the two: the floor, and its own
		// stake counted as for any miner, so without stake for nothing, and never for more than the floor, which
		// Params.Validate lets sit below min_stake.
		switch {
		case !openPhaseWelcomes(p, own, now):
			if own < required {
				continue
			}
		case k.welcomeWithheld(ctx, p, r.key, r.m.Creator, own, now):
			if own < required {
				continue
			}
			own = min(own, floor)
		default:
			own = floor
		}
		if own == 0 {
			continue
		}
		ppm := uint64(emissiontypes.FullPresencePpm)
		if pr.Enabled {
			// min(1, passed / denom), in millionths; passed is at most the challenges of the window.
			if ppm = min(ppm, passed*emissiontypes.FullPresencePpm/denom); ppm == 0 {
				continue
			}
		} else if !k.minerPresentAt(ctx, r.key, toHeight, p) {
			continue
		}
		if !k.workedSince(ctx, r.key, fromHeight) {
			continue
		}
		if !k.cardAllows(ctx, r.m.Creator, needCard, now) {
			continue
		}
		bz, aErr := k.addressCodec.StringToBytes(r.m.Creator)
		if aErr != nil {
			continue // a creator that does not decode earns nothing: its pay would have nowhere to go
		}
		out = append(out, emissiontypes.GPUPresence{Address: sdk.AccAddress(bz), OwnStake: own, PassedPpm: ppm})
	}
	return out, nil
}

// CheckEpochBlocks is what x/emission asks before it accepts an emission epoch of epochBlocks blocks with
// GPU presence paid: the cadence rule between the two modules (types.CheckPresenceCadence), on the params
// of x/jobs. Unreadable params refuse.
func (s PresenceSource) CheckEpochBlocks(ctx context.Context, epochBlocks uint64) error {
	p, err := s.k.Params.Get(ctx)
	if err != nil {
		return err
	}
	return types.CheckPresenceCadence(p, epochBlocks, true)
}

// notePresenceCheck counts one availability challenge passed in the miner's presence window, for a
// challenge rolled at rollHeight. A challenge rolled before the miner registered is not complete for it
// and does not count.
//
// The count is dated by the window it belongs to, the one x/emission opened at its last epoch
// (PresenceWindowStart). An epoch closes the window whether it pays GPU presence or not (presence off, the
// reserve model, a deferred epoch), and only a paid one calls GPUPresence: a count of an earlier window is
// therefore restarted here, and read as nothing there.
func (k Keeper) notePresenceCheck(ctx context.Context, minerID string, rollHeight uint64) error {
	reg, err := k.MinerRegisteredHeight.Get(ctx, minerID)
	if err != nil || rollHeight < reg {
		return nil // no registration date (counts nothing, rule of zero), or a challenge from before it
	}
	window, err := k.emissionKeeper.PresenceWindowStart(ctx)
	if err != nil {
		return nil // the window cannot be named: count nothing rather than count in the wrong one
	}
	c, err := k.PresenceChecksPassed.Get(ctx, minerID)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return err
	}
	if c.Window != window {
		c = types.PresenceCount{Window: window}
	}
	c.Passed++
	return k.PresenceChecksPassed.Set(ctx, minerID, c)
}

// windowChallenges is the number of availability challenges rolled in [from, to): one at every multiple of
// eb (runAvailabilityEpoch). A challenge rolled at from is answered by the window's own transactions, since
// x/emission closes the window in its BeginBlock and the roll happens in the EndBlocker.
func windowChallenges(from, to, eb uint64) uint64 {
	if eb == 0 || to <= from {
		return 0
	}
	upTo := func(h uint64) uint64 { return h/eb + 1 } // multiples of eb in [0, h]
	n := upTo(to - 1)
	if from > 0 {
		n -= upTo(from - 1)
	}
	return n
}

// workedSince says whether the miner anchored a commit or gave a verdict at or after the height. The
// window's transactions run from the block fromHeight, whose own work came after the call that closed the
// previous window, so a commit of that block counts here and in no other window.
func (k Keeper) workedSince(ctx context.Context, minerID string, fromHeight uint64) bool {
	if h, ok := k.lastCommitHeight(ctx, minerID); ok && h >= fromHeight {
		return true
	}
	if h, err := k.MinerLastVerdictHeight.Get(ctx, minerID); err == nil && h >= fromHeight {
		return true
	}
	return false
}

// PayeeOf names the account the miner whose creator is minerAddr is paid at: its payout address, or
// its operator (payee.go::PayeeOf). A miner that does not exist has no payee.
func (s PresenceSource) PayeeOf(ctx context.Context, minerAddr sdk.AccAddress) (sdk.AccAddress, error) {
	id, err := types.DeriveMinerID(minerAddr)
	if err != nil {
		return nil, err
	}
	m, err := s.k.Miner.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	bz, err := s.k.addressCodec.StringToBytes(PayeeOf(m))
	if err != nil {
		return nil, err
	}
	return sdk.AccAddress(bz), nil
}
