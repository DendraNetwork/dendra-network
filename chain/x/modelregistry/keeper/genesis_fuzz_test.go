package keeper_test

import (
	"bytes"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
)

func FuzzGenesisExportImport(f *testing.F) {
	for _, n := range []uint64{0, 1, 10000, ^uint64(0)} {
		f.Add(n, "model")
	}
	f.Fuzz(func(t *testing.T, n uint64, text string) {
		if len(text) > 4096 {
			t.Skip()
		}
		fixture := initFixture(t)
		gen := types.DefaultGenesis()
		m := model(text, types.ModelKind_MODEL_KIND_TEXT, int64(n%1000)+1)
		if n%2 == 0 {
			m.SunsetHeight = m.ActivateHeight + 10
		}
		gen.Models = []types.Model{m}
		if gen.Validate() != nil {
			return
		}
		// The import runs at a height above 1: the heights are absolute, and an import at 0 or 1 refuses a
		// record dated above 1 (R7 of the review of S8, keeper/genesis.go).
		ctx := sdk.UnwrapSDKContext(fixture.ctx).WithBlockHeight(2000)
		require.NoError(t, fixture.keeper.InitGenesis(ctx, *gen))
		first, err := fixture.keeper.ExportGenesis(ctx)
		require.NoError(t, err)
		other := initFixture(t)
		require.NoError(t, other.keeper.InitGenesis(sdk.UnwrapSDKContext(other.ctx).WithBlockHeight(2001), *first))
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
