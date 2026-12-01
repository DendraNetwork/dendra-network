package keeper_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// A bootstrap records the supply bank has loaded, so the first epoch measures the burns since
// genesis instead of none.
func TestGenesisBootstrapRecordsTheInitialSupply(t *testing.T) {
	f := initFixture(t)
	f.bank.supply = 10_000_000_000_000
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *types.DefaultGenesis()))
	got, err := f.keeper.LastSupply.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(10_000_000_000_000), got)

	// The first epoch then sees the burn: 1 DNDR burned, the work flow is gated at 1.5x of it.
	f.bank.supply -= 1_000_000
	f.bank.spendable = keeper.GenesisReserveU
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(int64(keeper.EpochBlocks))
	require.NoError(t, f.keeper.RunEpoch(ctx))
	w, err := f.keeper.WorkPool.Get(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1_500_000), w, "the first epoch pays work for the demand since genesis")
}

func TestGenesisRefusesACarriedStateWithoutLastSupply(t *testing.T) {
	f := initFixture(t)
	f.bank.supply = 10_000_000_000_000
	gs := types.DefaultGenesis()
	gs.State = &types.EmissionState{Reserve: 1000}
	err := f.keeper.InitGenesis(f.ctx, *gs)
	require.ErrorContains(t, err, "last_supply = 0")

	gs.State.LastSupply = f.bank.supply
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *gs))
}

func TestGenesisAcceptsAZeroLastSupplyWhenNothingIsOwedOrNothingCirculates(t *testing.T) {
	f := initFixture(t)
	f.bank.supply = 10_000_000_000_000
	gs := types.DefaultGenesis()
	gs.State = &types.EmissionState{} // promises nothing: the simulation genesis
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *gs))

	g := initFixture(t)
	g.bank.supply = 0
	gs.State = &types.EmissionState{Reserve: 1000}
	require.NoError(t, g.keeper.InitGenesis(g.ctx, *gs), "no coin in circulation: a zero supply is the true value")
}

// No genesis writes a presence key unless it carries a presence state, and a carried state crosses
// export and import unchanged.
func TestGenesisPresenceState(t *testing.T) {
	f := initFixture(t)
	gs := types.DefaultGenesis()
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *gs))
	_, err := f.keeper.Presence.Get(f.ctx)
	require.Error(t, err, "the reserve split model writes no presence state")
	out, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Nil(t, out.Presence)

	// A genesis of the presence model writes no presence key either: the first epoch writes it, so an
	// export taken before that epoch re-imports to the same bytes.
	g := initFixture(t)
	p := launchPresence()
	gs = &types.GenesisState{Params: p, State: &types.EmissionState{}}
	require.NoError(t, g.keeper.InitGenesis(g.ctx, *gs))
	_, err = g.keeper.Presence.Get(g.ctx)
	require.Error(t, err)
	exported, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	require.Nil(t, exported.Presence)
	g2 := initFixture(t)
	require.NoError(t, g2.keeper.InitGenesis(g2.ctx, *exported))
	require.Equal(t, storeBytes(g.ctx, g.storeKey), storeBytes(g2.ctx, g2.storeKey), "export then import is an identity")

	carried := types.PresenceState{FactorPpm: 729_000, EpochInPeriod: 5, PeriodOutflow: 9, PastPeriodOutflows: []uint64{1, 2, 3},
		GpuPaidTotal: 4, DelegatorPaidTotal: 5, SweptTotal: 6}
	h := initFixture(t)
	gs.Presence = &carried
	require.NoError(t, h.keeper.InitGenesis(h.ctx, *gs))
	out, err = h.keeper.ExportGenesis(h.ctx)
	require.NoError(t, err)
	require.Equal(t, &carried, out.Presence)

	bad := carried
	bad.FactorPpm = types.FactorOne + 1
	gs.Presence = &bad
	k := initFixture(t)
	require.Error(t, k.keeper.InitGenesis(k.ctx, *gs), "a factor above the launch rates is refused")
	bad = carried
	bad.PastPeriodOutflows = make([]uint64, types.MaxPeriodsPerYear)
	gs.Presence = &bad
	require.Error(t, gs.Validate(), "more closed periods than any year holds is refused")

	// A vote that shortened the year leaves one period too many until the next close: it still loads.
	longer := carried
	longer.PastPeriodOutflows = []uint64{1, 2, 3, 4, 5}
	gs.Presence = &longer
	require.NoError(t, gs.Validate())
	l := initFixture(t)
	require.NoError(t, l.keeper.InitGenesis(l.ctx, *gs))
}

func storeBytes(ctx context.Context, key *storetypes.KVStoreKey) string {
	var sb strings.Builder
	it := sdk.UnwrapSDKContext(ctx).KVStore(key).Iterator(nil, nil)
	defer it.Close()
	for ; it.Valid(); it.Next() {
		fmt.Fprintf(&sb, "%x=%x;", it.Key(), it.Value())
	}
	return sb.String()
}
