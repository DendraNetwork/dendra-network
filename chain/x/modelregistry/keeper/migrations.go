package keeper

import (
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// Migrator carries the in-place store migrations of x/modelregistry, one per ConsensusVersion step. The module
// registers each step in `module/module.go::AppModule.RegisterServices`, and an upgrade handler runs them through
// `RunMigrations` (app/upgrades.go).
type Migrator struct {
	k Keeper
}

func NewMigrator(k Keeper) Migrator { return Migrator{k: k} }

// Migrate1to2 gives an input price to the work models that a registry of version 1 stored without one: a quarter
// of the output price (G63), or the output price itself below 4 udndr, where a quarter rounds to zero. Without it,
// every work record of such a state breaks the rule of `types/model.go::ValidatePrices`, and an export of that state
// no longer loads (`keeper/genesis.go::Keeper.InitGenesis`).
//
// It rewrites only the records it gives an input price, under the key it read them at. A record whose input price
// is set keeps it, and a judge or an embedder, which carries no price, is never rewritten: a second run writes
// nothing. It runs no other rule of a record: a refusal at the upgrade height would halt the chain over a record
// that governance can correct with MsgSetModelPrice.
func (m Migrator) Migrate1to2(ctx sdk.Context) error {
	type entry struct {
		key string
		md  types.Model
	}
	var fill []entry
	if err := m.k.Models.Walk(ctx, nil, func(key string, md types.Model) (bool, error) {
		if types.IsWorkKind(md.Kind) && md.PriceInPerMtokUdndr == 0 && inputPriceOf(md.PriceOutPerMtokUdndr) != 0 {
			fill = append(fill, entry{key, md})
		}
		return false, nil
	}); err != nil {
		return fmt.Errorf("modelregistry migration 1 to 2: reading the models: %w", err)
	}
	// The writes come after the walk: the store is not written under its own iterator.
	for _, e := range fill {
		e.md.PriceInPerMtokUdndr = inputPriceOf(e.md.PriceOutPerMtokUdndr)
		if err := m.k.Models.Set(ctx, e.key, e.md); err != nil {
			return fmt.Errorf("modelregistry migration 1 to 2: writing model %q: %w", e.key, err)
		}
	}
	return nil
}

// inputPriceOf is the input price Migrate1to2 gives a work model whose output price is out: out / 4, or out
// itself below 4.
func inputPriceOf(out uint64) uint64 {
	if out < 4 {
		return out
	}
	return out / 4
}
