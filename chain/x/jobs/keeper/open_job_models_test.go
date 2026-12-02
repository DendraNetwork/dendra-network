package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

const (
	omText  = "text-model"
	omJudge = "judge-model"
	omEmbed = "embed-model"
)

// armedRegistry enforces the registry and registers one text model (minimum fee 500), one judge and one
// embedder, all active from height 1. It returns a context at height 10 and a funded client.
func armedRegistry(t *testing.T, f *fixture) (sdk.Context, types.MsgServer, string) {
	t.Helper()
	p := keeper.RedundantTestParams()
	p.EnforceModelRegistry = true
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	text := testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT)
	text.MinJobFeeUdndr = 500
	f.modelReg.put(text)
	f.modelReg.put(testModel(omJudge, mrtypes.ModelKind_MODEL_KIND_JUDGE))
	f.modelReg.put(testModel(omEmbed, mrtypes.ModelKind_MODEL_KIND_EMBEDDING))
	client, err := f.addressCodec.BytesToString([]byte("modelClient_________________"))
	require.NoError(t, err)
	// Every miner already in the pool serves the three models, so the subject of a case is the model,
	// never the pool. The served-list cases set their own lists.
	serveAllMiners(t, f, omText, omJudge, omEmbed)
	return sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(10), keeper.NewMsgServerImpl(f.keeper), client
}

// serveAllMiners makes every stored miner list `ids`, dated at height 0.
func serveAllMiners(t *testing.T, f *fixture, ids ...string) {
	t.Helper()
	var all []types.Miner
	require.NoError(t, f.keeper.Miner.Walk(f.ctx, nil, func(_ string, m types.Miner) (bool, error) {
		all = append(all, m)
		return false, nil
	}))
	for _, m := range all {
		serve(t, f, m, 0, ids...)
	}
}

// Opening freezes three models on the job: the one the client named, and the judge and embedder in force.
func TestOpenJobFreezesThreeModels(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	ctx, srv, client := armedRegistry(t, f)

	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "j1", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	job, err := f.keeper.Job.Get(ctx, "j1")
	require.NoError(t, err)
	require.Equal(t, omText, job.ModelId)
	require.Equal(t, omJudge, job.JudgeModelId)
	require.Equal(t, omEmbed, job.EmbedModelId)

	// A new judge activating later does not move a job already open.
	later := testModel("judge-v2", mrtypes.ModelKind_MODEL_KIND_JUDGE)
	later.ActivateHeight = 50
	f.modelReg.put(later)
	serveAllMiners(t, f, omText, omJudge, omEmbed, "judge-v2")
	_, err = srv.OpenJob(ctx.WithBlockHeight(60), &types.MsgOpenJob{Creator: client, JobId: "j2", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	job2, err := f.keeper.Job.Get(ctx, "j2")
	require.NoError(t, err)
	require.Equal(t, "judge-v2", job2.JudgeModelId, "a job opened after the switch takes the new judge")
	job, err = f.keeper.Job.Get(ctx, "j1")
	require.NoError(t, err)
	require.Equal(t, omJudge, job.JudgeModelId, "the first job keeps its judge")
}

// The fee must reach the model's minimum, and nothing is escrowed when it does not.
func TestOpenJobFeeBelowModelMinimum(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	ctx, srv, client := armedRegistry(t, f)
	clientAddr, err := f.addressCodec.StringToBytes(client)
	require.NoError(t, err)
	before := f.bank.balOf(sdk.AccAddress(clientAddr))

	_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "cheap", Fee: 499, ModelId: omText})
	require.ErrorIs(t, err, sdkerrors.ErrInsufficientFee)
	require.Equal(t, before, f.bank.balOf(sdk.AccAddress(clientAddr)), "a refused opening escrows nothing")
	has, err := f.keeper.Job.Has(ctx, "cheap")
	require.NoError(t, err)
	require.False(t, has)
}

// Registry enforced: a model is required, and it must be a work model usable at the job's anchor, with a
// judge and an embedder in force there.
func TestOpenJobRefusesUnusableModels(t *testing.T) {
	cases := map[string]struct {
		model string
		want  string // the reason the refusal must give
		setup func(f *fixture)
	}{
		"no model":      {model: "", want: "model_id required"},
		"unknown model": {model: "ghost", want: "is not active at the job's anchor"},
		"judge model":   {model: omJudge, want: "a job runs on a text or image model"},
		"model announced, not active at the anchor": {model: "next", want: "is not active at the job's anchor", setup: func(f *fixture) {
			m := testModel("next", mrtypes.ModelKind_MODEL_KIND_TEXT)
			m.ActivateHeight = 10 // the anchor of an opening at height 10 is 9
			f.modelReg.put(m)
		}},
		"model past its sunset": {model: omText, want: "is not active at the job's anchor", setup: func(f *fixture) {
			m := f.modelReg.models[omText]
			m.SunsetHeight = 9
			f.modelReg.put(m)
		}},
		"model revoked": {model: omText, want: "is not active at the job's anchor", setup: func(f *fixture) {
			m := f.modelReg.models[omText]
			m.RevokedHeight = 20
			f.modelReg.put(m)
		}},
		"no judge in force": {model: omText, want: "no judge model in force", setup: func(f *fixture) { delete(f.modelReg.models, omJudge) }},
		"no embedder in force": {model: omText, want: "no embedding model in force", setup: func(f *fixture) {
			delete(f.modelReg.models, omEmbed)
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := initFixture(t)
			seedJurorPool(t, f, 5)
			ctx, srv, client := armedRegistry(t, f)
			if tc.setup != nil {
				tc.setup(f)
			}
			_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "j", Fee: 500, ModelId: tc.model})
			require.ErrorContains(t, err, tc.want)
			has, herr := f.keeper.Job.Has(ctx, "j")
			require.NoError(t, herr)
			require.False(t, has)
		})
	}
}

// The model is read at the job's anchor, the block before the opening: a model activating at h can be
// used by a job opened at h+1, not at h.
func TestOpenJobReadsTheModelAtTheAnchor(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	ctx, srv, client := armedRegistry(t, f)
	m := testModel("fresh", mrtypes.ModelKind_MODEL_KIND_TEXT)
	m.ActivateHeight = 20
	f.modelReg.put(m)
	serveAllMiners(t, f, omText, omJudge, omEmbed, "fresh")
	_, err := srv.OpenJob(ctx.WithBlockHeight(20), &types.MsgOpenJob{Creator: client, JobId: "a", Fee: 1, ModelId: "fresh"})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	_, err = srv.OpenJob(ctx.WithBlockHeight(21), &types.MsgOpenJob{Creator: client, JobId: "b", Fee: 1, ModelId: "fresh"})
	require.NoError(t, err)
}

// Registry not enforced: a model id is refused (nothing would apply it), and a job carries no model.
func TestOpenJobRefusesModelWhenDisarmed(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(10)
	f.modelReg.put(testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT))
	client, err := f.addressCodec.BytesToString([]byte("modelClient_________________"))
	require.NoError(t, err)

	_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "named", Fee: 10, ModelId: omText})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "plain", Fee: 10})
	require.NoError(t, err)
	job, err := f.keeper.Job.Get(ctx, "plain")
	require.NoError(t, err)
	require.Empty(t, job.ModelId)
	require.Empty(t, job.JudgeModelId)
	require.Empty(t, job.EmbedModelId)
}
