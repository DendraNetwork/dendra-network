package app

import (
	"strings"
	"testing"

	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	"github.com/stretchr/testify/require"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The real application runs the x/modelregistry step from version 1 to 2 through RunMigrations, the call an upgrade
// handler makes (upgrades.go): the module registers it with the application's configurator, and a work record
// stored without input price comes out with a quarter of its output price, a judge as it was. No plan of this
// binary runs it yet: it is in place for the plan that will.
func TestModelregistryMigrationRunsThroughRunMigrations(t *testing.T) {
	app := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()})
	ctx := app.NewNextBlockContext(cmtproto.Header{Height: 10, ChainID: "modelregistry-migration"}).
		WithHeaderInfo(header.Info{Height: 10, ChainID: "modelregistry-migration"})

	record := func(id string, kind modelregistrytypes.ModelKind, digit string) modelregistrytypes.Model {
		return modelregistrytypes.Model{
			Id: id, Kind: kind, ParamCount: 8_000_000_000, MinMemMb: 8192, ActivateHeight: 1,
			Engines: []string{"ollama-0.34.4"}, License: "apache-2.0",
			Artifacts: []modelregistrytypes.Artifact{{
				Path: "model.gguf", Sha256: strings.Repeat(digit, 64), SizeBytes: 1 << 30, HfRepo: "org/model",
				HfRevision: strings.Repeat("a", 40), Role: modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Format: "gguf",
				MerkleRoot: strings.Repeat(digit+"f", 32),
			}},
			Compute: modelregistrytypes.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", ParallelSlots: 4, ContextTokens: 8192},
		}
	}
	text := record("text", modelregistrytypes.ModelKind_MODEL_KIND_TEXT, "1")
	text.MinJobFeeUdndr, text.PriceOutPerMtokUdndr = 2_000, 2_000_000
	judge := record("judge", modelregistrytypes.ModelKind_MODEL_KIND_JUDGE, "2")
	require.NoError(t, app.ModelregistryKeeper.Models.Set(ctx, text.Id, text))
	require.NoError(t, app.ModelregistryKeeper.Models.Set(ctx, judge.Id, judge))

	vm := app.ModuleManager.GetVersionMap()
	require.Equal(t, uint64(2), vm[modelregistrytypes.ModuleName], "premise: this binary's x/modelregistry is at version 2")
	vm[modelregistrytypes.ModuleName] = 1
	after, err := app.ModuleManager.RunMigrations(ctx, app.Configurator(), vm)
	require.NoError(t, err)
	require.Equal(t, uint64(2), after[modelregistrytypes.ModuleName])

	got, ok := app.ModelregistryKeeper.GetModel(ctx, "text")
	require.True(t, ok)
	require.Equal(t, uint64(500_000), got.PriceInPerMtokUdndr, "a quarter of the output price")
	want := text
	want.PriceInPerMtokUdndr = 500_000
	require.Equal(t, want, got)
	gotJudge, _ := app.ModelregistryKeeper.GetModel(ctx, "judge")
	require.Equal(t, judge, gotJudge)
}
