package keeper_test

import (
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// servedFixture registers three models (one announced for height 100) and one miner created at height 5.
func servedFixture(t *testing.T) (*fixture, types.MsgServer, sdk.Context, string, string) {
	t.Helper()
	f := initFixture(t)
	f.modelReg.put(testModel("a", mrtypes.ModelKind_MODEL_KIND_TEXT))
	f.modelReg.put(testModel("b", mrtypes.ModelKind_MODEL_KIND_EMBEDDING))
	next := testModel("next", mrtypes.ModelKind_MODEL_KIND_TEXT)
	next.ActivateHeight = 100
	f.modelReg.put(next)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(5)
	op := ssAddr20(t, f, "served-op")
	id := deriveIDFor(t, f, op)
	_, err := srv.CreateMiner(ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: op, Operator: op, MinerId: id, Stake: 1000,
		ServedModels: []string{"b", "a"}})
	require.NoError(t, err)
	return f, srv, ctx, op, id
}

// The served list is sorted, dated by the chain, bounded, and holds only declarable models.
func TestServedModelsBoundedAndDated(t *testing.T) {
	f, srv, ctx, op, id := servedFixture(t)
	m, err := f.keeper.Miner.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []types.ServedModel{{ModelId: "a", SinceHeight: 5}, {ModelId: "b", SinceHeight: 5}}, m.Served,
		"sorted by id, dated at the registration height")

	// A model added later is dated at its own height; a model kept keeps its date. An announced model
	// that is not active yet can be declared, so the kit can preload it.
	_, err = srv.SetServedModels(ctx.WithBlockHeight(40), &types.MsgSetServedModels{Creator: op, MinerId: id, ModelIds: []string{"next", "a"}})
	require.NoError(t, err)
	m, err = f.keeper.Miner.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, []types.ServedModel{{ModelId: "a", SinceHeight: 5}, {ModelId: "next", SinceHeight: 40}}, m.Served)

	// Refusals leave the list unchanged.
	for name, ids := range map[string][]string{
		"duplicate":  {"a", "a"},
		"unknown":    {"a", "ghost"},
		"invalid id": {"a b"},
	} {
		_, err = srv.SetServedModels(ctx.WithBlockHeight(50), &types.MsgSetServedModels{Creator: op, MinerId: id, ModelIds: ids})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, name)
	}
	revoked := f.modelReg.models["a"]
	revoked.RevokedHeight = 45
	f.modelReg.put(revoked)
	_, err = srv.SetServedModels(ctx.WithBlockHeight(50), &types.MsgSetServedModels{Creator: op, MinerId: id, ModelIds: []string{"a"}})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "a revoked model is not declarable")

	// The bound: max_served_models entries at most, and 0 declares nothing.
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.MaxServedModels = 1
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	_, err = srv.SetServedModels(ctx.WithBlockHeight(50), &types.MsgSetServedModels{Creator: op, MinerId: id, ModelIds: []string{"b", "next"}})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	_, err = srv.SetServedModels(ctx.WithBlockHeight(50), &types.MsgSetServedModels{Creator: op, MinerId: id, ModelIds: []string{"b"}})
	require.NoError(t, err)
	p.MaxServedModels = 0
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	_, err = srv.SetServedModels(ctx.WithBlockHeight(50), &types.MsgSetServedModels{Creator: op, MinerId: id, ModelIds: []string{"b"}})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "max_served_models 0 declares nothing")
	_, err = srv.SetServedModels(ctx.WithBlockHeight(50), &types.MsgSetServedModels{Creator: op, MinerId: id})
	require.NoError(t, err, "an empty list clears the declaration")
	m, err = f.keeper.Miner.Get(ctx, id)
	require.NoError(t, err)
	require.Empty(t, m.Served)
}

// Only the miner's operator sets its list, and only for a registered miner.
func TestServedModelsSignedByTheOperator(t *testing.T) {
	_, srv, ctx, _, id := servedFixture(t)
	f2 := initFixture(t)
	other := ssAddr20(t, f2, "someone-else")
	_, err := srv.SetServedModels(ctx, &types.MsgSetServedModels{Creator: other, MinerId: id, ModelIds: []string{"a"}})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	_, err = srv.SetServedModels(ctx, &types.MsgSetServedModels{Creator: other, MinerId: "dmnr1absent", ModelIds: []string{"a"}})
	require.ErrorIs(t, err, sdkerrors.ErrKeyNotFound)
}

// CreateMiner applies the same rules, before the bond is taken.
func TestCreateMinerRefusesAnUndeclarableModel(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(5)
	op := ssAddr20(t, f, "served-op-2")
	id := deriveIDFor(t, f, op)
	_, err := srv.CreateMiner(ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: op, Operator: op, MinerId: id, Stake: 1000, ServedModels: []string{"ghost"}})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	has, err := f.keeper.Miner.Has(ctx, id)
	require.NoError(t, err)
	require.False(t, has)
}

// An update of the miner's other fields keeps its served list.
func TestUpdateMinerKeepsTheServedList(t *testing.T) {
	f, srv, ctx, op, id := servedFixture(t)
	m, err := f.keeper.Miner.Get(ctx, id)
	require.NoError(t, err)
	_, err = srv.UpdateMiner(ctx, &types.MsgUpdateMiner{Creator: m.Creator, MinerId: id, Operator: op, Region: "eu"})
	require.NoError(t, err)
	after, err := f.keeper.Miner.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, m.Served, after.Served)
	require.Equal(t, "eu", after.Region)
}

// A genesis miner's list follows the rules of the message path, its length bounded by the record bound
// MaxServedModelsCap: max_served_models bounds new declarations only, and a vote that lowers it leaves
// the lists already declared (R3 of the review of S8).
func TestGenesisValidatesTheServedList(t *testing.T) {
	m := registeredMiner(t, 7, 1000)
	gs := types.DefaultGenesis()
	gs.Params.MaxServedModels = 2
	var tooMany []types.ServedModel
	for i := 0; i <= int(types.MaxServedModelsCap); i++ {
		tooMany = append(tooMany, types.ServedModel{ModelId: fmt.Sprintf("m%03d", i)})
	}
	for name, served := range map[string][]types.ServedModel{
		"unsorted":  {{ModelId: "b"}, {ModelId: "a"}},
		"duplicate": {{ModelId: "a"}, {ModelId: "a"}},
		"too many":  tooMany,
		"bad id":    {{ModelId: "a b"}},
		"negative":  {{ModelId: "a", SinceHeight: -1}},
	} {
		mm := m
		mm.Served = served
		gs.MinerMap = []types.Miner{mm}
		require.Error(t, keeper.ValidateButForTheMode(gs), name)
	}
	m.Served = []types.ServedModel{{ModelId: "a", SinceHeight: 3}, {ModelId: "b"}, {ModelId: "c"}}
	gs.MinerMap = []types.Miner{m}
	keeper.RequireValidButForTheMode(t, gs, "three models declared before a vote lowered max_served_models to 2")
}
