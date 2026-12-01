package keeper

import (
	"context"
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// InitGenesis initializes the module's state from a provided genesis state: the params, then the models
// laid down at genesis, without a governance round, and the schedule index derived from them.
func (k Keeper) InitGenesis(ctx context.Context, genState types.GenesisState) error {
	// No init path may install an unvalidated genesis, and `validate-genesis` is not an init path: a
	// hand-made, imported or third-party genesis reaches this function directly. Every model goes through
	// the same record rules as `MsgRegisterModel` (`types/model.go::Model.ValidateBasic`), so a model
	// without a pinned artifact, or with a mutable source revision, cannot be installed at all.
	if err := genState.Validate(); err != nil {
		return fmt.Errorf("invalid modelregistry genesis (refused at load time): %w", err)
	}
	// Every height of a record is absolute (R7). An import at height 0 or 1 restarts the heights, and a
	// record dated above 1 would read as announced, or a revocation as not yet happened (a revoked judge
	// back in force): such a state is exported at a height, never at zero height. A new chain starts at 1
	// with its models active at 1.
	if h := sdk.UnwrapSDKContext(ctx).BlockHeight(); h <= 1 {
		for _, m := range genState.Models {
			if m.ActivateHeight > 1 || m.SunsetHeight > 1 || m.RevokedHeight > 1 || m.RegisteredHeight > 1 {
				return fmt.Errorf("model %q carries heights above 1 in an import at height %d: "+
					"the registry heights are absolute, export at a height instead of a zero-height export", m.Id, h)
			}
		}
	}
	if err := k.Params.Set(ctx, genState.Params); err != nil {
		return err
	}
	for _, m := range genState.Models {
		if err := k.setModel(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// ExportGenesis returns the module's exported genesis. The schedule index is not exported: InitGenesis
// rebuilds it from the models.
func (k Keeper) ExportGenesis(ctx context.Context) (*types.GenesisState, error) {
	var err error

	genesis := types.DefaultGenesis()
	genesis.Params, err = k.Params.Get(ctx)
	if err != nil {
		return nil, err
	}

	if err = k.Models.Walk(ctx, nil, func(_ string, m types.Model) (bool, error) {
		genesis.Models = append(genesis.Models, m)
		return false, nil
	}); err != nil {
		return nil, err
	}

	return genesis, nil
}
