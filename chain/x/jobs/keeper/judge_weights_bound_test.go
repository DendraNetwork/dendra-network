package keeper_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G155: the upper bound of a judges' period. A list or a trap root names a period no higher than the block that
// writes it plus one emission epoch (msg_server_judge_weights.go::maxPostablePeriod). Without it, one list for a
// far period, signed by a stolen key or by a service a node lied to, made every later list refused (a period must
// be above the last one) and froze the judges' pay until an upgrade.

// boundFixture is a keeper fixture whose signer is named, at `height`, with an emission epoch of `epochBlocks`.
func boundFixture(t *testing.T, height int64, epochBlocks uint64) (*fixture, types.MsgServer, string) {
	t.Helper()
	f := initFixture(t)
	signer := ssAddr20(t, f, "g155-signer")
	p := keeper.RedundantTestParams()
	p.JudgeWeightsSigner = signer
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	f.emission.epochBlocks = epochBlocks
	f.ctx = sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(height)
	return f, keeper.NewMsgServerImpl(f.keeper), signer
}

// nextBoundaryOf is the service's period (cmd/dendra-judge-weights/schedule.go::nextBoundary): the first multiple
// of epochBlocks above the height it read, the height whose BeginBlock pays the judges.
func nextBoundaryOf(height, epochBlocks uint64) uint64 { return (height/epochBlocks + 1) * epochBlocks }

func g155Root() string { return strings.Repeat("ab", 32) }

// Rule: a period above the height plus one epoch is refused, a list and a trap root alike, and nothing is written;
// the height plus one epoch itself is accepted. Fails on the code without the bound: the far list is accepted, and
// the honest list after it refused.
func TestG155_APeriodAboveOneEpochIsRefused(t *testing.T) {
	const h, e = 1050, 100
	f, srv, signer := boundFixture(t, h, e)
	for _, far := range []uint64{h + e + 1, 10 * (h + e), math.MaxUint64} {
		_, err := srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: far,
			Entries: []types.JudgeWeight{{MinerId: "j", WeightBps: 10000}}})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "list for period %d at height %d", far, h)
		_, err = srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: signer, Period: far, Root: g155Root()})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "trap root for period %d at height %d", far, h)
		has, err := f.keeper.JudgeTrapRoots.Has(f.ctx, far)
		require.NoError(t, err)
		require.False(t, has)
	}
	// Period 0 stays refused: for a list the last period (0) already refuses it, for a trap root only checkPeriod does.
	_, err := srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: signer, Period: 0, Root: g155Root()})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "trap root for period 0")
	_, err = f.keeper.JudgeWeightsPeriod.Get(f.ctx)
	require.True(t, errors.Is(err, collections.ErrNotFound), "no period written: %v", err)

	// The honest list of the next boundary still goes in after the refusals, and so does the bound itself.
	_, err = srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: nextBoundaryOf(h, e)})
	require.NoError(t, err)
	_, err = srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: h + e})
	require.NoError(t, err)
	_, err = srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: signer, Period: h + e, Root: g155Root()})
	require.NoError(t, err)
	last, err := f.keeper.JudgeWeightsPeriod.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(h+e), last)
}

// Rule: the service's period is never refused. It posts for the next boundary of the height it read, and the block
// that includes the transaction is that height or later, before the boundary: the period is at most that height
// plus one epoch. Sampled over epochs of 1 to 100 blocks, the heights around a boundary, and the inclusion delays.
func TestG155_TheHonestBoundaryIsNeverRefused(t *testing.T) {
	for _, e := range []uint64{1, 2, 3, 7, 100} {
		heights := []uint64{1, 2, e - 1, e, e + 1, 2*e - 1, 2 * e, 2*e + 1, 3*e + 1}
		for _, read := range heights {
			if read == 0 {
				continue
			}
			b := nextBoundaryOf(read, e)
			for _, incl := range []uint64{read, read + 1, b - 1} {
				if incl < read || incl >= b {
					continue
				}
				f, srv, signer := boundFixture(t, int64(incl), e)
				_, err := srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: b})
				require.NoError(t, err, "epoch %d, read at %d, included at %d, period %d", e, read, incl, b)
				_, err = srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: signer, Period: b, Root: g155Root()})
				require.NoError(t, err, "trap root: epoch %d, read at %d, included at %d, period %d", e, read, incl, b)
			}
		}
	}
}

// Rule (the pay): after the last list a stolen key posts, a new signer named by a vote posts its own list within
// one epoch. The key posts the highest period it can; the new signer's boundaries up to it are refused (a period
// must be above the last), and the first boundary above it is accepted. Fails on the code without the bound: the
// key posts MaxUint64 and no later list is ever accepted.
func TestG155_AfterAStolenKeyTheNewSignerPostsWithinOneEpoch(t *testing.T) {
	const h, e = 1050, 100
	f, srv, thief := boundFixture(t, h, e)
	_, err := srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: thief, Period: math.MaxUint64})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "the far period that froze the pay")
	_, err = srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: thief, Period: h + e})
	require.NoError(t, err, "the highest period the key can reach")

	honest := ssAddr20(t, f, "g155-new-signer")
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.JudgeWeightsSigner = honest
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))

	// Before the key's period, the next boundary is at or below it: refused, the key's list pays that boundary.
	before := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h + 10)
	_, err = srv.PostJudgeWeights(before, &types.MsgPostJudgeWeights{Signer: honest, Period: nextBoundaryOf(h+10, e)})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	// From the key's period on, the next boundary is above it: accepted, at most one epoch after the theft.
	after := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h + e)
	_, err = srv.PostJudgeWeights(after, &types.MsgPostJudgeWeights{Signer: honest, Period: nextBoundaryOf(h+e, e)})
	require.NoError(t, err)
	// The pay reads the last period posted (judge_pay.go::TakeJudgeSeats): the new signer's from now on.
	last, err := f.keeper.JudgeWeightsPeriod.Get(after)
	require.NoError(t, err)
	require.Equal(t, nextBoundaryOf(h+e, e), last)
}

// Rule (zero): with no emission epoch to bound the period by, every period is refused. An epoch_blocks of 0 (the
// emission params absent, which PresenceEpochBlocks reports as 0), a height of 0 or below, emission params that
// cannot be read, and a keeper built without x/emission.
func TestG155_NoBoundRefusesEveryPeriod(t *testing.T) {
	f, srv, signer := boundFixture(t, 1050, 0)
	_, err := srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: 1})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "epoch_blocks 0")
	_, err = srv.PostTrapRoot(f.ctx, &types.MsgPostTrapRoot{Signer: signer, Period: 1, Root: g155Root()})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "epoch_blocks 0, trap root")

	f, srv, signer = boundFixture(t, 0, 100)
	_, err = srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: 1})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "height 0")

	for name, em := range map[string]types.EmissionKeeper{
		"unreadable":    failingEpochEmission{&mockEmissionKeeper{epochBlocks: 100}},
		"no x/emission": nil,
	} {
		k, ctx, signer := boundKeeperWith(t, em)
		srv := keeper.NewMsgServerImpl(k)
		_, err := srv.PostJudgeWeights(ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: 1})
		require.ErrorIs(t, err, sdkerrors.ErrLogic, name)
		_, err = srv.PostTrapRoot(ctx, &types.MsgPostTrapRoot{Signer: signer, Period: 1, Root: g155Root()})
		require.ErrorIs(t, err, sdkerrors.ErrLogic, name+", trap root")
	}
}

// Rule: the sum height + epoch_blocks does not wrap. An epoch_blocks near 2^64 (Params.Validate caps it at 2^32,
// so only a broken emission keeper reports one) saturates the bound instead of wrapping it below the height.
func TestG155_TheBoundDoesNotWrap(t *testing.T) {
	f, srv, signer := boundFixture(t, 10, math.MaxUint64-5)
	_, err := srv.PostJudgeWeights(f.ctx, &types.MsgPostJudgeWeights{Signer: signer, Period: 5})
	require.NoError(t, err, "a wrapped bound (10 + 2^64-6 = 4) would refuse period 5")
}

// failingEpochEmission is an emission keeper whose params cannot be read.
type failingEpochEmission struct{ *mockEmissionKeeper }

func (failingEpochEmission) PresenceEpochBlocks(context.Context) (uint64, bool, error) {
	return 0, false, errors.New("emission params unreadable")
}

// boundKeeperWith builds a jobs keeper over `em` (nil: no x/emission, as a module bench does), at height 1050, its
// signer named.
func boundKeeperWith(t *testing.T, em types.EmissionKeeper) (keeper.Keeper, sdk.Context, string) {
	t.Helper()
	encCfg := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	ac := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_g155")).Ctx.WithBlockHeight(1050)
	k := keeper.NewKeeper(runtime.NewKVStoreService(key), encCfg.Codec, ac, authtypes.NewModuleAddress(types.GovModuleName),
		newMockBank(), em, &mockModelRegistry{})
	b := make([]byte, 20)
	copy(b, "g155-signer")
	signer, err := ac.BytesToString(b)
	require.NoError(t, err)
	p := keeper.RedundantTestParams()
	p.JudgeWeightsSigner = signer
	require.NoError(t, k.Params.Set(ctx, p))
	return k, ctx, signer
}
