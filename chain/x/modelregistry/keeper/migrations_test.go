package keeper_test

import (
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/module"
	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// storedAtVersion1 writes m as the registry of version 1 stored it: straight into the store, the schedule index
// beside a judge or an embedder, and no rule run, since no binary of version 1 knew the input price.
func storedAtVersion1(t *testing.T, f *fixture, m types.Model) {
	t.Helper()
	require.NoError(t, f.keeper.Models.Set(f.ctx, m.Id, m))
	if types.IsScheduledKind(m.Kind) {
		require.NoError(t, f.keeper.KindSchedule.Set(f.ctx, collections.Join(int32(m.Kind), m.ActivateHeight), m.Id))
	}
}

// version1 is a record of the registry of version 1: model(id, kind, 1) without input price, at the output price
// out when it is a work model.
func version1(id string, kind types.ModelKind, out uint64) types.Model {
	m := model(id, kind, 1)
	m.PriceInPerMtokUdndr = 0
	if types.IsWorkKind(kind) {
		m.PriceOutPerMtokUdndr = out
	}
	return m
}

func migrate(t *testing.T, f *fixture) {
	t.Helper()
	require.NoError(t, keeper.NewMigrator(f.keeper).Migrate1to2(sdk.UnwrapSDKContext(f.ctx)))
}

// storeBytes is the encoding of every record and of the schedule index, in the order of the store.
func storeBytes(t *testing.T, f *fixture) []byte {
	t.Helper()
	var out []byte
	require.NoError(t, f.keeper.Models.Walk(f.ctx, nil, func(id string, m types.Model) (bool, error) {
		b, err := proto.Marshal(&m)
		require.NoError(t, err)
		out = append(append(append(out, id...), 0), b...)
		return false, nil
	}))
	require.NoError(t, f.keeper.KindSchedule.Walk(f.ctx, nil, func(k collections.Pair[int32, int64], id string) (bool, error) {
		out = append(append(out, byte(k.K1()), byte(k.K2())), id...)
		return false, nil
	}))
	return out
}

// A work model of version 1 has no input price: the migration gives it a quarter of its output price (G63), or the
// output price itself below 4 udndr, where a quarter would round to zero. Revoked and ended records included: an
// export carries them, and the genesis validation reads them. Every other field stays as stored.
func TestMigrate1to2SetsAQuarterOfTheOutputPrice(t *testing.T) {
	f, _, _ := registryFixture(t)
	revoked := version1("revoked", types.ModelKind_MODEL_KIND_TEXT, 2_000)
	revoked.RevokedHeight = 5
	ended := version1("ended", types.ModelKind_MODEL_KIND_IMAGE, 1_000)
	ended.SunsetHeight = 50
	records := map[string]struct {
		m    types.Model
		want uint64
	}{
		"text":    {version1("text", types.ModelKind_MODEL_KIND_TEXT, 2_000_000), 500_000},
		"image":   {version1("image", types.ModelKind_MODEL_KIND_IMAGE, 1_200_000), 300_000},
		"seven":   {version1("seven", types.ModelKind_MODEL_KIND_TEXT, 7), 1},
		"four":    {version1("four", types.ModelKind_MODEL_KIND_TEXT, 4), 1},
		"three":   {version1("three", types.ModelKind_MODEL_KIND_TEXT, 3), 3},
		"one":     {version1("one", types.ModelKind_MODEL_KIND_TEXT, 1), 1},
		"bound":   {version1("bound", types.ModelKind_MODEL_KIND_TEXT, types.MaxPriceUdndr), types.MaxPriceUdndr / 4},
		"revoked": {revoked, 500},
		"ended":   {ended, 250},
	}
	for _, r := range records {
		storedAtVersion1(t, f, r.m)
	}
	migrate(t, f)
	for id, r := range records {
		got, ok := f.keeper.GetModel(f.ctx, id)
		require.True(t, ok, id)
		want := r.m
		want.PriceInPerMtokUdndr = r.want
		require.Equal(t, want, got, "%s: the input price is filled and nothing else moves", id)
		require.NoError(t, types.ValidatePrices(got.Kind, got.MinJobFeeUdndr, got.PriceOutPerMtokUdndr, got.PriceInPerMtokUdndr), id)
	}
}

// A registry of version 1 held no price to a bound above (its ValidatePrices asked only that the fee and the output
// price be above zero), so a work record may carry an output price or a fee above the total supply. The migration
// does not halt on it and does not lower it: it gives the record its input price, a quarter of the output price
// without wrapping, and runs no other rule. The record then breaks the bound of `types/model.go::ValidatePrices` and
// an export of the state does not load until governance sets its prices again with MsgSetModelPrice, which a live
// record takes and a revoked one does not (keeper/msg_server_model.go::SetModelPrice).
func TestMigrate1to2LeavesAPriceAboveTheTotalSupplyToGovernance(t *testing.T) {
	f, srv, auth := registryFixture(t)
	const top, bound = ^uint64(0), types.MaxPriceUdndr
	fee := version1("fee", types.ModelKind_MODEL_KIND_IMAGE, 2_000)
	fee.MinJobFeeUdndr = top
	revoked := version1("revoked", types.ModelKind_MODEL_KIND_TEXT, bound+1)
	revoked.RevokedHeight = 5
	for _, m := range []types.Model{version1("top", types.ModelKind_MODEL_KIND_TEXT, top),
		version1("over", types.ModelKind_MODEL_KIND_TEXT, bound+1), fee, revoked} {
		storedAtVersion1(t, f, m)
	}
	migrate(t, f)
	for id, in := range map[string]uint64{"top": top / 4, "over": (bound + 1) / 4, "fee": 500, "revoked": (bound + 1) / 4} {
		got, _ := f.keeper.GetModel(f.ctx, id)
		require.Equal(t, in, got.PriceInPerMtokUdndr, "%s: the input price is a quarter of the output price", id)
		require.ErrorContains(t, types.ValidatePrices(got.Kind, got.MinJobFeeUdndr, got.PriceOutPerMtokUdndr, got.PriceInPerMtokUdndr),
			"must not exceed the total supply", "%s: the migration leaves the price above the bound", id)
	}
	gen, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.ErrorContains(t, gen.Validate(), "must not exceed the total supply", "the migrated state does not load yet")

	set := &types.MsgSetModelPrice{Authority: auth, MinJobFeeUdndr: bound, PriceOutPerMtokUdndr: bound, PriceInPerMtokUdndr: bound / 4}
	for _, id := range []string{"top", "over", "fee"} {
		set.Id = id
		_, err := srv.SetModelPrice(at(f, 20), set)
		require.NoError(t, err, "%s: governance sets the prices again", id)
	}
	set.Id = "revoked"
	_, err = srv.SetModelPrice(at(f, 20), set)
	require.ErrorIs(t, err, types.ErrModelState, "a revoked record takes no price")
	gen, err = f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.ErrorContains(t, gen.Validate(), "model revoked: price_out_per_mtok_udndr must not exceed the total supply",
		"the revoked record alone still keeps the export from loading")
}

// An input price already set is the one governance or the genesis chose: the migration keeps it, whatever its ratio
// to the output price.
func TestMigrate1to2KeepsAnInputPriceAlreadySet(t *testing.T) {
	f, _, _ := registryFixture(t)
	for id, in := range map[string]uint64{"high": 1_500, "flat": 2_000, "low": 1} {
		m := version1(id, types.ModelKind_MODEL_KIND_TEXT, 2_000)
		m.PriceInPerMtokUdndr = in
		storedAtVersion1(t, f, m)
	}
	before := storeBytes(t, f)
	migrate(t, f)
	require.Equal(t, before, storeBytes(t, f), "no byte moves")
	got, _ := f.keeper.GetModel(f.ctx, "high")
	require.Equal(t, uint64(1_500), got.PriceInPerMtokUdndr)
}

// A judge or an embedder is never paid per job: the migration leaves its record and its schedule entry byte for
// byte, even a record that carries an output price no rule admits, written straight into the store.
func TestMigrate1to2LeavesJudgesAndEmbeddersAlone(t *testing.T) {
	f, _, _ := registryFixture(t)
	storedAtVersion1(t, f, version1("judge", types.ModelKind_MODEL_KIND_JUDGE, 0))
	storedAtVersion1(t, f, version1("embed", types.ModelKind_MODEL_KIND_EMBEDDING, 0))
	priced := version1("priced-judge", types.ModelKind_MODEL_KIND_JUDGE, 0)
	priced.ActivateHeight = 2
	priced.MinJobFeeUdndr, priced.PriceOutPerMtokUdndr = 1_000, 2_000
	storedAtVersion1(t, f, priced)
	before := storeBytes(t, f)
	migrate(t, f)
	require.Equal(t, before, storeBytes(t, f), "no byte of a judge or an embedder moves")
	got, _ := f.keeper.GetModel(f.ctx, "priced-judge")
	require.Zero(t, got.PriceInPerMtokUdndr)
}

// A second run changes no byte, and neither does a run over a state the migration already wrote: the step can be
// replayed.
func TestMigrate1to2IsIdempotent(t *testing.T) {
	f, _, _ := registryFixture(t)
	storedAtVersion1(t, f, version1("text", types.ModelKind_MODEL_KIND_TEXT, 2_000_000))
	storedAtVersion1(t, f, version1("small", types.ModelKind_MODEL_KIND_TEXT, 3))
	storedAtVersion1(t, f, version1("judge", types.ModelKind_MODEL_KIND_JUDGE, 0))
	migrate(t, f)
	once := storeBytes(t, f)
	migrate(t, f)
	require.Equal(t, once, storeBytes(t, f))
}

// What the migration is for: a state of version 1 does not load, since every work record lacks its input price,
// and the same state migrated exports a genesis that validates and loads in a new registry.
func TestMigrate1to2LeavesAStateThatLoads(t *testing.T) {
	f, _, _ := registryFixture(t)
	storedAtVersion1(t, f, version1("text", types.ModelKind_MODEL_KIND_TEXT, 2_000_000))
	storedAtVersion1(t, f, version1("judge", types.ModelKind_MODEL_KIND_JUDGE, 0))
	storedAtVersion1(t, f, version1("embed", types.ModelKind_MODEL_KIND_EMBEDDING, 0))
	gen, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.ErrorContains(t, gen.Validate(), "price_in_per_mtok_udndr > 0", "premise: a state of version 1 does not load")

	migrate(t, f)
	gen, err = f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.NoError(t, gen.Validate())
	other := initFixture(t)
	require.NoError(t, other.keeper.InitGenesis(sdk.UnwrapSDKContext(other.ctx).WithBlockHeight(2000), *gen))
}

// The version moves to 2 so that RunMigrations runs Migrate1to2 on a state of version 1 (app/upgrades.go); the
// step is registered by the module (module/module.go::AppModule.RegisterServices), and the application replays it
// through RunMigrations (app/modelregistry_migration_test.go).
func TestModelregistryConsensusVersionIsTwo(t *testing.T) {
	require.Equal(t, uint64(2), module.AppModule{}.ConsensusVersion())
}
