package app

import (
	"testing"

	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The epoch 15 plan is not registered in the real application of this epoch, which a chain reaches from a new
// genesis only. A passed proposal naming the plan finds no handler here, and the upgrade keeper's ApplyUpgrade,
// the call the upgrade module makes at the planned height, refuses it and moves no version and records no done
// height, on the state an epoch 14 node carries. Replaces the test of the plan's handler running on that state,
// and the test of that handler at an availability boundary on a hand-made context (the boundary is replayed
// through real blocks in upgrade_epoch15_availability_blocks_test.go), both written when this binary applied the
// plan.
func TestUpgradeEpoch15PlanIsNotRegisteredInThisBinary(t *testing.T) {
	require.NotContains(t, upgradePlans, UpgradeEpoch15, "this binary applies no plan of an earlier epoch")

	app := New(log.NewNopLogger(), dbm.NewMemDB(), true,
		simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()})
	require.False(t, app.UpgradeKeeper.HasHandler(UpgradeEpoch15))

	ctx := app.NewUncachedContext(false, cmtproto.Header{Height: 10, ChainID: "epoch15-rehearsal"}).
		WithHeaderInfo(header.Info{Height: 10, ChainID: "epoch15-rehearsal"})
	vm := app.ModuleManager.GetVersionMap()
	require.Equal(t, uint64(5), vm[jobstypes.ModuleName], "premise: this binary's x/jobs is at version 5")
	vm[jobstypes.ModuleName] = 1 // what the epoch-14 node recorded at its genesis
	require.NoError(t, app.UpgradeKeeper.SetModuleVersionMap(ctx, vm))

	require.ErrorContains(t, app.UpgradeKeeper.ApplyUpgrade(ctx, upgradetypes.Plan{Name: UpgradeEpoch15, Height: 10}),
		"without first checking HasHandler")

	after, err := app.UpgradeKeeper.GetModuleVersionMap(ctx)
	require.NoError(t, err)
	require.Equal(t, vm, after, "no version moved")
	done, err := app.UpgradeKeeper.GetDoneHeight(ctx, UpgradeEpoch15)
	require.NoError(t, err)
	require.Zero(t, done, "no plan is recorded as applied")
}
