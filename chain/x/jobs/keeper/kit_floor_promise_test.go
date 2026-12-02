package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The promise of the kit floor notice is written by the chain, and only by a vote that lowers the notice: a
// vote on any other field leaves it as it was, so the governance tool reads that vote as changing its targets
// and nothing else. The value a vote carries in the field is ignored.
func TestKitFloorPromiseMovesOnlyWithALowering(t *testing.T) {
	f := initFixture(t)
	keeper.OptimisticInForce(t, f.keeper, f.ctx)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at := func(h int64) sdk.Context { return sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h) }
	read := func() types.Params {
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		return p
	}
	vote := func(h int64, p types.Params) {
		_, err := srv.UpdateParams(at(h), &types.MsgUpdateParams{Authority: f.authority, Params: p})
		require.NoError(t, err)
	}

	p := read()
	p.AssignmentStakeCapMultiple, p.KitFloorRaiseNotBefore = 3, 999
	vote(1000, p)
	require.Zero(t, read().KitFloorRaiseNotBefore, "a vote on another field keeps the promise, whatever it carries")

	p = read()
	p.MinKitFloorNoticeBlocks = 1
	vote(1000, p)
	require.Equal(t, uint64(1000)+types.DefaultMinKitFloorNoticeBlocks, read().KitFloorRaiseNotBefore,
		"lowering the notice promises the end of the former one")

	p = read()
	p.AssignmentStakeCapMultiple, p.KitFloorRaiseNotBefore = 4, 0
	vote(2000, p)
	require.Equal(t, uint64(1000)+types.DefaultMinKitFloorNoticeBlocks, read().KitFloorRaiseNotBefore,
		"a later vote cannot clear the promise")
}
