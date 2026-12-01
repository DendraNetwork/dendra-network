package keeper

import (
	"context"
	"errors"
	"fmt"
	"os"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// InitGenesis initializes the module's state from a provided genesis state.
func (k Keeper) InitGenesis(ctx context.Context, genState types.GenesisState) error {
	if err := k.Params.Set(ctx, genState.Params); err != nil {
		return err
	}
	// The counter is not the money, and genesis is the last moment that can still say so.
	//
	// `Reserve` is a counter. The coins it counts live in the module account, and nothing in this file
	// puts them there: a genesis can announce a Reserve of 3.3 M DNDR while crediting an ordinary account
	// instead. One wrong address in a genesis builder is enough, and every balance query afterwards looks
	// right, because both numbers exist.
	//
	// The chain then starts and stays healthy until the first epoch. At that height `RunEpoch` moves the
	// security tranche out of an empty account, the transfer fails, and the epoch is deferred, then
	// deferred again at every epoch after it. The reward budget becomes unreachable: `WorkPool` and
	// `AvailPool` stay at zero, every `MsgClaimSubsidy` answers "work pool is empty", and no validator is
	// paid. Nothing reports it before that block, because the deferral is quiet on purpose: a transient
	// bank failure must not halt the chain.
	//
	// So the check belongs here, where refusing costs a configuration file instead of a chain reset.
	// `bank` initialises before this module (app_config.go), so the balance is already readable, and
	// `x/mint` is not registered: there is no later source for these coins, so a Reserve the module
	// cannot cover is a misconfiguration.
	//
	// It compares the counter to the balance. `config.yml` and the genesis builder both declare the
	// module account funded; a gate that read the declared intent would pass while the deployed file
	// diverged from it.
	//
	// Refusing to create a chain protects it; refusing to join an existing one only hurts. A network
	// whose genesis already puts the Reserve on an ordinary account keeps running, since it never
	// replays InitGenesis, while a node built from the published source would panic at InitChain.
	// Creating and joining run the same code over the same file and no field tells them apart, so the
	// operator says which one it is, explicitly and never by default.
	//
	// This cannot fork anything, which is the only reason it may be a switch: the guard only reads. It
	// writes no state and changes no value, so a node that skips it computes the same state as a node
	// that never had it. The variable decides whether this node starts, never what the chain agrees on.
	// It is an environment variable because InitGenesis sees no command line.
	if err := k.reserveIsBacked(ctx, genState); err != nil {
		if os.Getenv(allowUnbackedReserveEnv) != "1" {
			return err
		}
		// Logged once, at error level, because nothing downstream repeats it: the deferral events only
		// begin at the first epoch, which is a day away at epoch_blocks=17280 and the 5 s target interval.
		sdk.UnwrapSDKContext(ctx).Logger().Error(
			"emission reserve unbacked -- genesis loaded anyway because "+allowUnbackedReserveEnv+"=1. This chain "+
				"cannot pay rewards: every epoch defers with security_transfer_failed until the module account is "+
				"funded or the network restarts from a corrected genesis. Joining is legitimate; launching is not.",
			"detail", err.Error())
	}

	// Resume or bootstrap: the distinction this file has to make.
	//
	// Resetting the Reserve to `GenesisReserveU` and the epoch to 0 on every InitGenesis, without
	// looking at what genesis contains, would resurrect an already-spent Reserve on any export/import,
	// the usual step of a chain migration. It would also erase the unclaimed pools (subsidies owed to
	// miners would vanish while the coins backing them were counted again as Reserve) and fire an
	// epoch at the first block.
	//
	// `state` is an optional message, which is what makes the distinction possible: proto3 does not
	// separate "absent" from "zero" on a scalar, and an exhausted Reserve is legitimately zero. Absent
	// means a new chain, so bootstrap; present means resume, so restore as is, zeros included.
	if err := k.presenceAtGenesis(ctx, genState); err != nil {
		return err
	}

	// The supply the first epoch measures demand against. A carried state must say where the
	// last epoch left the supply: a zero there, with coins in circulation, is a field the genesis
	// forgot, and the reserve split model would read the whole first epoch as zero demand and release
	// no work. A bootstrap takes the supply bank has just loaded; nothing mints afterwards. A carried
	// state that promises nothing (Reserve and pools at zero) has no first epoch to starve, and the
	// simulation genesis is that state.
	supply := k.bankKeeper.GetSupply(ctx, "udndr").Amount
	if s := genState.State; s != nil && s.LastSupply == 0 && supply.IsPositive() && s.Reserve|s.WorkPool|s.AvailPool != 0 {
		return fmt.Errorf("emission: genesis state carries last_supply = 0 while %s udndr are in circulation. "+
			"Write state.last_supply: the supply at the last epoch for an exported chain, the initial supply for a new one; "+
			"left at 0 the first epoch measures no demand and the reserve split model releases no work", supply.String())
	}

	if s := genState.State; s != nil {
		if err := k.Reserve.Set(ctx, s.Reserve); err != nil {
			return err
		}
		if err := k.WorkPool.Set(ctx, s.WorkPool); err != nil {
			return err
		}
		if err := k.AvailPool.Set(ctx, s.AvailPool); err != nil {
			return err
		}
		if err := k.SecurityDistributedTotal.Set(ctx, s.SecurityDistributedTotal); err != nil {
			return err
		}
		if err := k.LastEpoch.Set(ctx, s.LastEpoch); err != nil {
			return err
		}
		if err := k.LastSupply.Set(ctx, s.LastSupply); err != nil {
			return err
		}
		if err := k.WorkPaidTotal.Set(ctx, s.WorkPaidTotal); err != nil {
			return err
		}
		if err := k.AvailPaidTotal.Set(ctx, s.AvailPaidTotal); err != nil {
			return err
		}
		// Epoch 16: written only when present, so that a state of an earlier chain, which never had
		// them, re-imports to the same bytes (absent reads as 0 everywhere).
		if s.JudgeFees > 0 {
			if err := k.JudgeFees.Set(ctx, s.JudgeFees); err != nil {
				return err
			}
		}
		if s.JudgePaidTotal > 0 {
			if err := k.JudgePaidTotal.Set(ctx, s.JudgePaidTotal); err != nil {
				return err
			}
		}
		if s.UnwoundPaidTotal > 0 {
			return k.UnwoundPaidTotal.Set(ctx, s.UnwoundPaidTotal)
		}
		return nil
	}

	// Bootstrap of a new chain (Reserve = 3.3 M DNDR, epoch at 0).
	if err := k.Reserve.Set(ctx, GenesisReserveU); err != nil {
		return err
	}

	// The pockets and counters are set to zero explicitly, which makes the export/import round trip an
	// identity.
	//
	// Without these lines a new chain has no key at all for `workpool` / `availpool` / the security
	// total, because nothing writes them before the first epoch. `ExportGenesis` must still carry them:
	// proto3 does not distinguish "absent" from "zero" on a scalar, so the export writes zeros and the
	// import sets them. The re-imported chain would then hold keys the original did not:
	// semantically identical, different bytes, so a different app hash. These pockets hold money
	// (`WorkPool`/`AvailPool` are claimable), so hiding the difference behind an exception would blind
	// the round-trip test to a real divergence of the pools.
	//
	// Not writing a zero on import looks cheaper, but a pocket that was really emptied is legitimately 0
	// (`pay_work.go` writes `pool-amt`), so it would disappear on re-import: the same artifact, inverted
	// and rarer, so harder to see. Making presence uniform from bootstrap removes the case instead.
	//
	// The cost: more keys in the genesis state, so the genesis app hash changes. That is a consensus
	// change that requires a chain reset, and it shipped with the reset already planned. The two paid
	// totals of epoch 15 follow the same rule on a bootstrap; on a chain upgraded
	// in place they are absent until their first payout, and every reader treats absent as 0.
	if err := k.WorkPool.Set(ctx, 0); err != nil {
		return err
	}
	if err := k.AvailPool.Set(ctx, 0); err != nil {
		return err
	}
	if err := k.SecurityDistributedTotal.Set(ctx, 0); err != nil {
		return err
	}
	if err := k.WorkPaidTotal.Set(ctx, 0); err != nil {
		return err
	}
	if err := k.AvailPaidTotal.Set(ctx, 0); err != nil {
		return err
	}

	if err := k.LastEpoch.Set(ctx, 0); err != nil {
		return err
	}
	if !supply.IsUint64() {
		return fmt.Errorf("emission: the udndr supply %s does not fit the supply counter", supply.String())
	}
	return k.LastSupply.Set(ctx, supply.Uint64())
}

// presenceAtGenesis restores a carried presence state as it is. Without one it writes nothing,
// whatever the model: the first presence epoch starts at the launch rates (presence.go,
// presenceState), so a chain exported before that epoch re-imports to the same bytes, and a state of
// the reserve split model keeps the bytes it had before this model existed.
func (k Keeper) presenceAtGenesis(ctx context.Context, genState types.GenesisState) error {
	s := genState.Presence
	if s == nil {
		return nil
	}
	if err := s.Validate(); err != nil {
		return err
	}
	return k.Presence.Set(ctx, *s)
}

// ExportGenesis returns the module's exported genesis.
func (k Keeper) ExportGenesis(ctx context.Context) (*types.GenesisState, error) {
	var err error

	genesis := types.DefaultGenesis()
	genesis.Params, err = k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}

	// An absent Item is 0: that is the state of a chain that has not run yet, and carrying it as 0 is
	// exact, so absence is not an error here.
	get := func(it interface {
		Get(context.Context) (uint64, error)
	}) uint64 {
		v, e := it.Get(ctx)
		if e != nil {
			return 0
		}
		return v
	}
	genesis.State = &types.EmissionState{
		Reserve:                  get(k.Reserve),
		WorkPool:                 get(k.WorkPool),
		AvailPool:                get(k.AvailPool),
		SecurityDistributedTotal: get(k.SecurityDistributedTotal),
		LastEpoch:                get(k.LastEpoch),
		LastSupply:               get(k.LastSupply),
		WorkPaidTotal:            get(k.WorkPaidTotal),
		AvailPaidTotal:           get(k.AvailPaidTotal),
		JudgeFees:                get(k.JudgeFees),
		JudgePaidTotal:           get(k.JudgePaidTotal),
		UnwoundPaidTotal:         get(k.UnwoundPaidTotal),
	}
	// Absent stays absent: a chain that never ran the presence model exports none.
	if st, perr := k.Presence.Get(ctx); perr == nil {
		genesis.Presence = &st
	} else if !errors.Is(perr, collections.ErrNotFound) {
		return nil, perr
	}

	return genesis, nil
}

// reserveIsBacked refuses a genesis whose Reserve counter exceeds the coins the module account holds.
//
// Which Reserve is checked: on a resume, the value the export carried; on a bootstrap,
// `GenesisReserveU`, which the branch above is about to write. Both are claims about money that must
// already be there.
//
// It uses `SpendableCoins` rather than a raw balance because the pools pay out of spendable coins
// (`pay_work.go`, `pay_avail.go`) and `RunEpoch` moves spendable coins, so spendable is the quantity
// that decides whether the module can honour its counter. A vested or locked balance would satisfy a
// naive balance check and still defer every epoch.
//
// A zero Reserve needs no backing: an exhausted Reserve is a legitimate end state, and an export
// carrying it must re-import.
//
// It only returns an error and writes nothing, which lets the caller downgrade it to a logged warning
// for an operator joining an already-unbacked network, with no risk of divergence.

// allowUnbackedReserveEnv is the only way past the refusal, set to "1" by an operator who knows the
// network they are joining is already unbacked. When it is absent or holds any other value, the
// refusal stands. Compose forwards only the variables it names, so this one has to be listed in
// deploy/testnet-node/docker-compose.yml to reach the container at all.
const allowUnbackedReserveEnv = "DENDRA_ALLOW_UNBACKED_RESERVE"

// The counter to back is the whole identity, not a third of it.
//
// `RunEpoch` states the invariant this module lives by: `balance(emission module) == Reserve +
// WorkPool + AvailPool`, because security is the only flow that leaves the module; work and
// availability stay there as counters awaiting their own payout path (`pay_work.go`, `pay_avail.go`,
// both of which read `SpendableCoins` of that address before sending). Checking `Reserve` alone
// would accept a genesis that declares pools nothing backs: the chain boots, looks healthy, and the
// shortfall surfaces at the first work or availability payment. `SecurityDistributedTotal` is not
// summed on purpose: those coins are sent out to `fee_collector`, so requiring the module to still
// hold them would refuse a correct genesis. Neither are the two paid totals: they count what has
// already left.
//
// The sum is computed in a width that cannot wrap: three uint64 counters can overflow uint64, and an
// overflow here would understate what must be backed, the reassuring direction, on the check that
// decides whether the chain may start at all.
func (k Keeper) reserveIsBacked(ctx context.Context, genState types.GenesisState) error {
	resv, work, avail, judges := GenesisReserveU, uint64(0), uint64(0), uint64(0)
	if s := genState.State; s != nil {
		resv, work, avail, judges = s.Reserve, s.WorkPool, s.AvailPool, s.JudgeFees
	}
	// Epoch 16: the judges' fees are coins this module holds too.
	declaredBig := math.NewIntFromUint64(resv).
		Add(math.NewIntFromUint64(work)).
		Add(math.NewIntFromUint64(avail)).
		Add(math.NewIntFromUint64(judges))
	if declaredBig.IsZero() {
		return nil
	}
	// The sum stays a wide integer down to the message: it can pass 2^64, and converting it back to
	// uint64 there would panic at InitChain instead of refusing, escape hatch included.
	modAddr := authtypes.NewModuleAddress(types.ModuleName) // same derivation RunEpoch uses
	held := k.bankKeeper.SpendableCoins(ctx, modAddr).AmountOf("udndr")
	if held.LT(declaredBig) {
		return fmt.Errorf(
			"emission: the counters this module must hold (Reserve %d + WorkPool %d + AvailPool %d + JudgeFees %d = %s udndr) are "+
				"not backed by the module account %s, which holds %s udndr. The counter is not the money: these coins "+
				"must be credited to the module address in genesis, not to an ordinary account. Only the security "+
				"share leaves the module, so its total is excluded from this sum. Started unchecked, the chain looks healthy until "+
				"the first epoch and then defers every one of them (security_transfer_failed) -- reward budget "+
				"unreachable, work and availability payments short of coins, and nothing saying so before that "+
				"height. If you are joining a network already in this state rather than launching one, set "+
				allowUnbackedReserveEnv+"=1 and this becomes a logged warning instead of a refusal",
			resv, work, avail, judges, declaredBig.String(), modAddr.String(), held.String())
	}
	return nil
}
