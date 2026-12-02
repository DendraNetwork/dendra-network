package app

import (
	"math/rand"
	"testing"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/baseapp"
	sdk "github.com/cosmos/cosmos-sdk/types"
	simtypes "github.com/cosmos/cosmos-sdk/types/simulation"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/simulation"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

type simulationChecks struct {
	t          *testing.T
	app        *App
	operations int
	maxSurplus math.Int
}

func (c *simulationChecks) check(ctx sdk.Context) {
	c.t.Helper()
	checkSimulationEmission(c.t, ctx, c.app)
	surplus, err := jobsSurplus(ctx, c.app.JobsKeeper, c.app.BankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(jobstypes.ModuleName), "udndr").Amount)
	require.NoError(c.t, err)
	if surplus.GT(c.maxSurplus) {
		c.maxSurplus = surplus
	}
	// Check every denomination, including staking tokens in simulation genesis.
	balances, supply := sdk.Coins{}, sdk.Coins{}
	c.app.BankKeeper.IterateAllBalances(ctx, func(_ sdk.AccAddress, coin sdk.Coin) bool {
		require.False(c.t, coin.IsNegative())
		balances = balances.Add(coin)
		return false
	})
	c.app.BankKeeper.IterateTotalSupply(ctx, func(coin sdk.Coin) bool {
		supply = supply.Add(coin)
		return false
	})
	require.Equal(c.t, supply.String(), balances.String(), "bank supply must equal account balances")
}

func (c *simulationChecks) wrap(op simtypes.Operation) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accounts []simtypes.Account, chainID string) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg, future, err := op(r, app, ctx, accounts, chainID)
		if err == nil {
			c.operations++
			c.check(ctx)
		}
		for i := range future {
			future[i].Op = c.wrap(future[i].Op)
		}
		return msg, future, err
	}
}

func (c *simulationChecks) weighted(ops simulation.WeightedOperations) simulation.WeightedOperations {
	checked := make(simulation.WeightedOperations, len(ops))
	for i, op := range ops {
		checked[i] = simulation.NewWeightedOperation(op.Weight(), c.wrap(op.Op()))
	}
	return checked
}
