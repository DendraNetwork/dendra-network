package keeper_test

import (
	"context"
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func assertJobsAccounting(t *testing.T, f *fixture) math.Int {
	t.Helper()
	surplus, err := jobsSurplus(f.ctx, f.keeper, f.bank.mod[types.ModuleName].AmountOf("udndr"))
	require.NoError(t, err)
	t.Logf("jobs_surplus=%s", surplus)
	return surplus
}

func TestChainChecksJobsAccounting(t *testing.T) {
	f := initFixture(t)
	m := registeredMiner(t, 0x21, 1000)
	require.NoError(t, f.keeper.Miner.Set(f.ctx, m.MinerId, m))
	for id, job := range map[string]types.Job{
		"open":     {Fee: 100, State: "open"},
		"held":     {Fee: 999, State: "open+paid+optimistic+disputed", DisputeBond: 11},
		"refunded": {Fee: 999, State: "open+expired+refunded"},
		"resolved": {Fee: 999, State: "open+paid+disputed+resolved", DisputeBond: 999},
	} {
		require.NoError(t, f.keeper.Job.Set(f.ctx, id, job))
	}
	for _, entry := range []struct {
		item   collections.Map[string, uint64]
		amount uint64
	}{
		{f.keeper.HeldFee, 7}, {f.keeper.HeldBurn, 3}, {f.keeper.HeldValidatorShare, 2},
		{f.keeper.HeldTeamShare, 1}, {f.keeper.HeldTreasuryShare, 4}, {f.keeper.HeldDemand, ^uint64(0)},
	} {
		require.NoError(t, entry.item.Set(f.ctx, "held", entry.amount))
	}
	require.NoError(t, f.keeper.Pools.Set(f.ctx, types.Pools{Treasury: 13, Team: 5, Validators: 2, MinerLocked: 3, MinerPaid: ^uint64(0), TrainingPaid: ^uint64(0)}))
	// Bonds 1000 + unpaid fee 100 + dispute bond 11 + retained 17 + pools 23.
	for _, test := range []struct {
		balance, surplus int64
		deficit          bool
	}{{1151, 0, false}, {1160, 9, false}, {1150, -1, true}} {
		surplus, err := jobsSurplus(f.ctx, f.keeper, math.NewInt(test.balance))
		require.Equal(t, test.surplus, surplus.Int64())
		if test.deficit {
			require.ErrorContains(t, err, "jobs underbacked")
		} else {
			require.NoError(t, err)
		}
	}
}

type refusedBurnBank struct{ *mockBankKeeper }

func (refusedBurnBank) BurnCoins(context.Context, string, sdk.Coins) error {
	return fmt.Errorf("burn refused for accounting test")
}

func TestChainChecksJobsFailedBurnSurplus(t *testing.T) {
	f := initFixture(t)
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("accounting_burn")).Ctx
	enc := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	f.keeper = keeper.NewKeeper(runtime.NewKVStoreService(key), enc.Codec, f.addressCodec, authtypes.NewModuleAddress(types.GovModuleName), refusedBurnBank{f.bank}, f.emission, f.modelReg)
	f.ctx = ctx
	p := keeper.RedundantTestParams()
	p.AvailEpochBlocks, p.AvailDeadlineBlocks = 2, 1
	p.AvailSlashBps, p.AvailFailWindow, p.AvailFailK = 5000, 2, 2
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	m := registeredMiner(t, 0x21, 1000)
	require.NoError(t, f.keeper.Miner.Set(ctx, m.MinerId, m))
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(1000)))
	for _, height := range []int64{2, 4, 6} {
		require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(height)))
	}
	require.Equal(t, "500", assertJobsAccounting(t, f).String())
}
