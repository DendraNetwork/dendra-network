package keeper_test

import (
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/stretchr/testify/require"
)

func TestGenesis(t *testing.T) {
	genesisState := types.GenesisState{
		Params: types.DefaultParams(),
		// canonical models pinned at genesis: one work model, one judge, one embedder
		Models: []types.Model{
			model("llama3.1:8b-instruct-q4_K_M", types.ModelKind_MODEL_KIND_TEXT, 1),
			model("qwen3:30b-a3b-instruct-2507-q4_K_M", types.ModelKind_MODEL_KIND_JUDGE, 1),
			model("all-MiniLM-L6-v2", types.ModelKind_MODEL_KIND_EMBEDDING, 1),
		},
	}
	require.NoError(t, genesisState.Validate())

	f := initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, genesisState))

	_, ok := f.keeper.IsActiveAt(f.ctx, "llama3.1:8b-instruct-q4_K_M", 1)
	require.True(t, ok)
	_, ok = f.keeper.IsActiveAt(f.ctx, "model-unknown", 1)
	require.False(t, ok)
	// The schedule index is rebuilt from the models: the judge and the embedder are in force.
	j, ok := f.keeper.CurrentOfKind(f.ctx, types.ModelKind_MODEL_KIND_JUDGE, 1)
	require.True(t, ok)
	require.Equal(t, "qwen3:30b-a3b-instruct-2507-q4_K_M", j.Id)
	e, ok := f.keeper.CurrentOfKind(f.ctx, types.ModelKind_MODEL_KIND_EMBEDDING, 1)
	require.True(t, ok)
	require.Equal(t, "all-MiniLM-L6-v2", e.Id)

	got, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.EqualExportedValues(t, genesisState.Params, got.Params)
	require.Len(t, got.Models, 3)

	// A second chain started from the export answers the same schedule.
	other := initFixture(t)
	require.NoError(t, other.keeper.InitGenesis(other.ctx, *got))
	j2, ok := other.keeper.CurrentOfKind(other.ctx, types.ModelKind_MODEL_KIND_JUDGE, 1)
	require.True(t, ok)
	require.Equal(t, j.Id, j2.Id)
}

// Validate applies the record rules and the cross-record rules to the genesis models, and InitGenesis
// refuses what Validate refuses.
func TestGenesisValidateModels(t *testing.T) {
	text := model("text", types.ModelKind_MODEL_KIND_TEXT, 1)
	judge := model("judge", types.ModelKind_MODEL_KIND_JUDGE, 1)
	noArtifact := model("bare", types.ModelKind_MODEL_KIND_TEXT, 1)
	noArtifact.Artifacts = nil
	mutable := model("mutable", types.ModelKind_MODEL_KIND_TEXT, 1)
	mutable.Artifacts[0].HfRevision = "main"
	orphan := model("orphan", types.ModelKind_MODEL_KIND_TEXT, 1)
	orphan.Replaces = "absent"
	twin := model("text-2", types.ModelKind_MODEL_KIND_TEXT, 1)
	twin.Artifacts[0].Sha256 = sha("text")
	cases := map[string][]types.Model{
		"duplicate id":         {text, text},
		"empty id":             {{Id: ""}},
		"no artifact":          {noArtifact},
		"mutable revision":     {mutable},
		"two judges at height": {judge, model("judge-2", types.ModelKind_MODEL_KIND_JUDGE, 1)},
		"unknown predecessor":  {orphan},
		"same weights":         {text, twin},
	}
	for name, models := range cases {
		gs := types.GenesisState{Params: types.DefaultParams(), Models: models}
		require.Error(t, gs.Validate(), name)
		f := initFixture(t)
		require.Error(t, f.keeper.InitGenesis(f.ctx, gs), "%s: InitGenesis must refuse what Validate refuses", name)
	}
}

// CurrentModels: the active work models and the judge and embedder in force, with their sizes.
func TestCurrentModelsQuery(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("text-b", types.ModelKind_MODEL_KIND_TEXT, 200))
	register(t, f, srv, auth, 10, model("text-a", types.ModelKind_MODEL_KIND_TEXT, 200))
	register(t, f, srv, auth, 10, model("text-late", types.ModelKind_MODEL_KIND_TEXT, 900))
	register(t, f, srv, auth, 10, model("judge", types.ModelKind_MODEL_KIND_JUDGE, 200))
	q := keeper.NewQueryServerImpl(f.keeper)

	_, err := q.CurrentModels(f.ctx, nil)
	require.Error(t, err)
	_, err = q.CurrentModels(f.ctx, &types.QueryCurrentModelsRequest{Height: -1})
	require.Error(t, err)

	got, err := q.CurrentModels(f.ctx, &types.QueryCurrentModelsRequest{Height: 300})
	require.NoError(t, err)
	require.Equal(t, int64(300), got.Height)
	require.Len(t, got.Work, 2)
	require.Equal(t, "text-a", got.Work[0].Model.Id, "sorted by id")
	require.Equal(t, uint64(4<<30), got.Work[0].TotalSizeBytes)
	require.NotNil(t, got.Judge)
	require.Equal(t, "judge", got.Judge.Model.Id)
	require.Nil(t, got.Embedder, "no embedder in force")

	got, err = q.CurrentModels(at(f, 950), &types.QueryCurrentModelsRequest{})
	require.NoError(t, err)
	require.Equal(t, int64(950), got.Height, "height 0 reads the current block")
	require.Len(t, got.Work, 3)
}
