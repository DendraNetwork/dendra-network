package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// N4 of the review of S8, the variant kept, since no exclusion is for life: a declaration still resets the missed
// draws (the way back of an excluded judge), and a declaration that finds a count is no fee-free work message
// (free_work.go::freeWorkMiner): the way back costs the ordinary fee, as it did before the exemption. Leaving
// with judge = false clears the count too, so it pays as well.
func TestDeclarationWithMissedDrawsPaysItsFee(t *testing.T) {
	f, ctx, op, opBz := freeFixture(t)
	at := func(h int64) sdk.Context { return ctx.WithBlockHeight(h) }
	declare := func(judge bool) []sdk.Msg {
		return []sdk.Msg{&types.MsgDeclareJudge{Creator: op, MinerId: "mF", Judge: judge}}
	}
	free, err := f.keeper.FreeWork(at(10), declare(true), [][]byte{opBz}, true, 500)
	require.NoError(t, err)
	require.True(t, free, "no missed draw: the declaration is fee-free")

	require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, "mF", 2))
	for h, judge := range map[int64]bool{11: true, 12: false} {
		free, err = f.keeper.FreeWork(at(h), declare(judge), [][]byte{opBz}, true, 500)
		require.NoError(t, err)
		require.False(t, free, "judge = %v with two missed draws pays the ordinary fee", judge)
	}
	free, err = f.keeper.FreeWork(at(13), []sdk.Msg{commitOf(op, "mF")}, [][]byte{opBz}, true, 500)
	require.NoError(t, err)
	require.True(t, free, "the count prices the declaration only, not the miner's other work")

	_, err = keeper.NewMsgServerImpl(f.keeper).DeclareJudge(at(14), &types.MsgDeclareJudge{Creator: op, MinerId: "mF", Judge: true})
	require.NoError(t, err)
	has, err := f.keeper.MinerMissedDraws.Has(ctx, "mF")
	require.NoError(t, err)
	require.False(t, has, "the paid declaration resets the count: the way back of an excluded judge")
	free, err = f.keeper.FreeWork(at(15), declare(true), [][]byte{opBz}, true, 500)
	require.NoError(t, err)
	require.True(t, free, "with the count reset, the next declaration is fee-free again")
}
