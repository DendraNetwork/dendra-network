package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// kitParams: floor 2 in force, floor 3 announced from height 100, notice 50 blocks.
func kitParams() types.Params {
	p := keeper.RedundantTestParams()
	p.AvailEpochBlocks = 100
	p.MinKitVersion = 2
	p.NextMinKitVersion = 3
	p.NextMinKitVersionHeight = 100
	p.MinKitFloorNoticeBlocks = 50
	return p
}

// The announced floor applies from its height, not before; below the floor a presence proof is refused.
func TestKitFloorAppliesAtItsHeight(t *testing.T) {
	for _, c := range []struct {
		name     string
		h        int64
		kit      uint64
		accepted bool
	}{
		{"before the step, the current floor", 99, 2, true},
		{"before the step, below the current floor", 99, 1, false},
		{"at the step, the old kit is refused", 100, 2, false},
		{"at the step, the announced kit", 100, 3, true},
		{"no field reads 0, refused", 99, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := initFixture(t)
			require.NoError(t, f.keeper.Params.Set(f.ctx, kitParams()))
			opS := ssAddr20(t, f, "kit-floor-prover")
			require.NoError(t, gvSetMiner(f, f.ctx, "mKit", types.Miner{MinerId: "mKit", Operator: opS, Stake: 1000}))
			require.NoError(t, f.keeper.AvailChallenge.Set(f.ctx, "chal"))
			srv := keeper.NewMsgServerImpl(f.keeper)
			ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(c.h)
			_, err := srv.ProveAvailability(ctx, &types.MsgProveAvailability{Creator: opS, MinerId: "mKit", Challenge: "chal", KitVersion: c.kit})
			if c.accepted {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
			require.Contains(t, err.Error(), "kit floor")
		})
	}
}

// Every commit carries the kit number, refused below the floor in force at its height.
func TestCommitBelowKitFloorRefused(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.Params.Set(f.ctx, kitParams()))
	srv := keeper.NewMsgServerImpl(f.keeper)
	op, err := f.addressCodec.BytesToString([]byte("minerOperator_______________"))
	require.NoError(t, err)
	require.NoError(t, gvSetMiner(f, f.ctx, "m0", types.Miner{MinerId: "m0", Operator: op}))
	for _, j := range []string{"k1", "k2", "k3", "k4"} {
		require.NoError(t, f.keeper.Job.Set(f.ctx, j, types.Job{JobId: j}))
	}
	commit := func(h int64, job string, kit uint64) error {
		ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h)
		_, err := srv.CreateCommit(ctx, &types.MsgCreateCommit{Creator: op, JobId: job + "__m0", ResultCommit: embeddingHashOf("r"), Kind: "semantic", KitVersion: kit, AnswerHash: testAnswerHash})
		return err
	}
	require.ErrorIs(t, commit(50, "k1", 0), sdkerrors.ErrInvalidRequest, "a commit without the field reads 0")
	require.NoError(t, commit(50, "k2", 2))
	require.ErrorIs(t, commit(100, "k3", 2), sdkerrors.ErrInvalidRequest, "the announced floor is in force")
	require.NoError(t, commit(100, "k4", 3))
}

// Raising the floor needs the notice; lowering it is immediate; folding an announced floor in force into
// min_kit_version changes nothing and is allowed.
func TestKitFloorChangeNeedsNotice(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.Params.Set(f.ctx, kitParams()))
	srv := keeper.NewMsgServerImpl(f.keeper)
	update := func(h int64, mutate func(*types.Params)) error {
		// Each case starts from the same parameters in force; an accepted update would move them. The set is
		// in mode 1, the only one a vote takes since G160 (types/params.go::Validate).
		require.NoError(t, f.keeper.Params.Set(f.ctx, keeper.OptimisticOverlay(kitParams())))
		p := keeper.OptimisticOverlay(kitParams())
		mutate(&p)
		ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h)
		_, err := srv.UpdateParams(ctx, &types.MsgUpdateParams{Authority: f.authority, Params: p})
		return err
	}
	// At height 60 the notice window is [60, 110).
	require.Error(t, update(60, func(p *types.Params) { p.MinKitVersion = 3 }), "an immediate raise")
	require.Error(t, update(60, func(p *types.Params) { p.NextMinKitVersion = 4 }), "the step at 100 rises inside the window")
	require.Error(t, update(60, func(p *types.Params) { p.NextMinKitVersionHeight = 80 }), "the step moved earlier inside the window")
	require.NoError(t, update(60, func(p *types.Params) { p.NextMinKitVersion, p.NextMinKitVersionHeight = 4, 110 }),
		"a raise at the end of the notice")
	require.NoError(t, update(60, func(p *types.Params) { p.MinKitVersion = 1 }), "lowering is immediate")
	require.NoError(t, update(60, func(p *types.Params) { p.NextMinKitVersion, p.NextMinKitVersionHeight = 0, 0 }),
		"cancelling the announced raise lowers the floor")
	require.NoError(t, f.keeper.Params.Set(f.ctx, keeper.OptimisticOverlay(kitParams())))
	require.NoError(t, update(120, func(p *types.Params) { p.MinKitVersion, p.NextMinKitVersion, p.NextMinKitVersionHeight = 3, 0, 0 }),
		"folding the floor in force into min_kit_version")
}
