package keeper_test

import (
	"bytes"
	"cosmossdk.io/collections"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
	"testing"
)

func FuzzGenesisExportImport(f *testing.F) {
	for _, n := range []uint64{0, 1, 10000, ^uint64(0)} {
		f.Add(n, "model")
	}
	f.Fuzz(func(t *testing.T, n uint64, text string) {
		if len(text) > 4096 {
			t.Skip()
		}
		n %= 1_000_000
		fixture := initFixture(t)
		fixture.ctx = sdk.UnwrapSDKContext(fixture.ctx).WithBlockHeight(1000)
		gen := types.DefaultGenesis()
		gen.MinerMap = []types.Miner{registeredMiner(t, 0x21, n)}
		gen.JobMap = []types.Job{{JobId: "job", Fee: n, State: "open", Client: text}}
		require.NoError(t, fixture.keeper.InitGenesis(fixture.ctx, *gen))
		require.NoError(t, fixture.keeper.HeldFee.Set(fixture.ctx, "job", n))
		require.NoError(t, fixture.keeper.HeldBurn.Set(fixture.ctx, "job", n/10))
		require.NoError(t, fixture.keeper.PendingAudit.Set(fixture.ctx, collections.Join(int64(1001+n), "job")))
		first, err := fixture.keeper.ExportGenesis(fixture.ctx)
		require.NoError(t, err)
		other := initFixture(t)
		other.ctx = sdk.UnwrapSDKContext(other.ctx).WithBlockHeight(1000)
		require.NoError(t, other.keeper.InitGenesis(other.ctx, *first))
		second, err := other.keeper.ExportGenesis(other.ctx)
		require.NoError(t, err)
		a, err := proto.Marshal(first)
		require.NoError(t, err)
		b, err := proto.Marshal(second)
		require.NoError(t, err)
		if !bytes.Equal(a, b) {
			t.Fatalf("export/import changed bytes: %x -> %x", a, b)
		}
	})
}
