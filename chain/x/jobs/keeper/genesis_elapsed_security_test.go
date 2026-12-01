package keeper_test

import (
	"math"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestGenesisElapsedAgesDoNotChangeSign(t *testing.T) {
	for _, tc := range []struct {
		name   string
		height int64
		age    uint64
		want   uint64
	}{
		{"fresh", 100, 0, 100},
		{"recent", 100, 99, 1},
		{"equal", 100, 100, 0},
		{"older", 100, 101, 0},
		{"max_signed", 100, math.MaxInt64, 0},
		{"changes_sign", 100, 1 << 63, 0},
		{"max_unsigned", 100, math.MaxUint64, 0},
		{"zero_height", 0, math.MaxUint64, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			g := types.DefaultGenesis()
			g.HeldSinceElapsed = []types.Uint64Entry{{Key: "held", Value: tc.age}}
			g.CommitteeSinceElapsed = []types.Uint64Entry{{Key: "committee", Value: tc.age}}
			keeper.RequireValidButForTheMode(t, g, "genesis validation does not bound imported ages")
			ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(tc.height)
			require.NoError(t, f.keeper.InitGenesis(ctx, *g))
			held, err := f.keeper.HeldSince.Get(ctx, "held")
			require.NoError(t, err)
			committee, err := f.keeper.CommitteeSince.Get(ctx, "committee")
			require.NoError(t, err)
			require.Equal(t, tc.want, held)
			require.Equal(t, tc.want, committee)
		})
	}
}
