package modelregistry

import (
	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
	"github.com/cosmos/cosmos-sdk/codec"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestGenesisInitAndExportModels(t *testing.T) {
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("transient_model_module")).Ctx
	k := keeper.NewKeeper(runtime.NewKVStoreService(key), cdc, addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()), authtypes.NewModuleAddress(types.GovModuleName))
	m := NewAppModule(cdc, k, nil, nil)
	require.Panics(t, func() { m.InitGenesis(ctx, cdc, []byte("{")) })
	g := types.DefaultGenesis()
	g.Models = []types.Model{{
		Id: "m", Kind: types.ModelKind_MODEL_KIND_EMBEDDING, ParamCount: 22_700_000, MinMemMb: 512, ActivateHeight: 1,
		Engines: []string{"sentence-transformers"}, License: "apache-2.0",
		Artifacts: []types.Artifact{{Path: "model.safetensors", Sha256: strings.Repeat("e", 64), SizeBytes: 90_000_000,
			HfRepo: "sentence-transformers/all-MiniLM-L6-v2", HfRevision: strings.Repeat("c", 40),
			Role: types.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Format: "safetensors", MerkleRoot: strings.Repeat("f", 64)}},
		Compute: types.ComputeConfig{Engine: "sentence-transformers", KvCacheType: "f32", ParallelSlots: 1, ContextTokens: 256},
	}}
	raw, err := cdc.MarshalJSON(g)
	require.NoError(t, err)
	m.InitGenesis(ctx, cdc, raw)
	out := m.ExportGenesis(ctx, cdc)
	var got types.GenesisState
	require.NoError(t, cdc.UnmarshalJSON(out, &got))
	require.Equal(t, g.Models, got.Models)
}
