package keeper_test

import (
	"bytes"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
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
		n %= 1_000_000
		k, ctx, bank := accountingFixture(t, n*3)
		gen := types.DefaultGenesis()
		gen.State = &types.EmissionState{Reserve: n, WorkPool: n, AvailPool: n, LastSupply: bank.supply}
		require.NoError(t, k.InitGenesis(ctx, *gen))
		first, err := k.ExportGenesis(ctx)
		require.NoError(t, err)
		other, next, _ := accountingFixture(t, n*3)
		require.NoError(t, other.InitGenesis(next, *first))
		second, err := other.ExportGenesis(next)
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
