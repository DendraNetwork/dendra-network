package keeper_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"cosmossdk.io/core/address"
	corestore "cosmossdk.io/core/store"
	"cosmossdk.io/math"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// mockBankKeeper is an in-memory bank for the tests, so that the real escrow, slash and refund paths are
// exercised. An address with no explicit balance is treated as rich, so existing tests do not have to
// fund their creators; setBalance caps an account to exercise the insufficient-funds rejection.
type mockBankKeeper struct {
	bal    map[string]sdk.Coins // balance per address (bech32)
	mod    map[string]sdk.Coins // balance per module account (by name)
	burned sdk.Coins            // total burned, for test assertions
}

func newMockBank() *mockBankKeeper {
	return &mockBankKeeper{bal: map[string]sdk.Coins{}, mod: map[string]sdk.Coins{}}
}

func richCoins() sdk.Coins { return sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(1_000_000_000_000))) }

func (m *mockBankKeeper) balOf(a sdk.AccAddress) sdk.Coins {
	if c, ok := m.bal[a.String()]; ok {
		return c
	}
	return richCoins()
}

func (m *mockBankKeeper) setBalance(a sdk.AccAddress, c sdk.Coins) { m.bal[a.String()] = c }

func (m *mockBankKeeper) SpendableCoins(_ context.Context, a sdk.AccAddress) sdk.Coins {
	return m.balOf(a)
}

func (m *mockBankKeeper) SendCoins(_ context.Context, from, to sdk.AccAddress, amt sdk.Coins) error {
	fb := m.balOf(from)
	if !fb.IsAllGTE(amt) {
		return fmt.Errorf("insufficient balance: %s < %s", fb, amt)
	}
	m.bal[from.String()] = fb.Sub(amt...)
	m.bal[to.String()] = m.balOf(to).Add(amt...)
	return nil
}

func (m *mockBankKeeper) SendCoinsFromAccountToModule(_ context.Context, from sdk.AccAddress, moduleName string, amt sdk.Coins) error {
	fb := m.balOf(from)
	if !fb.IsAllGTE(amt) {
		return fmt.Errorf("insufficient balance: %s < %s", fb, amt)
	}
	m.bal[from.String()] = fb.Sub(amt...)
	m.mod[moduleName] = m.mod[moduleName].Add(amt...)
	return nil
}

func (m *mockBankKeeper) SendCoinsFromModuleToAccount(_ context.Context, moduleName string, to sdk.AccAddress, amt sdk.Coins) error {
	mb := m.mod[moduleName]
	if !mb.IsAllGTE(amt) {
		return fmt.Errorf("module %s has insufficient balance: %s < %s", moduleName, mb, amt)
	}
	m.mod[moduleName] = mb.Sub(amt...)
	m.bal[to.String()] = m.balOf(to).Add(amt...)
	return nil
}

// SendCoinsFromModuleToModule carries the validators' share from `jobs` to fee_collector.
// It debits the source module exactly like the module-to-account path, so a bench can check the escrow
// balance and the recipient module's balance with the same arithmetic.
func (m *mockBankKeeper) SendCoinsFromModuleToModule(_ context.Context, from, to string, amt sdk.Coins) error {
	mb := m.mod[from]
	if !mb.IsAllGTE(amt) {
		return fmt.Errorf("module %s has insufficient balance: %s < %s", from, mb, amt)
	}
	m.mod[from] = mb.Sub(amt...)
	m.mod[to] = m.mod[to].Add(amt...)
	return nil
}

func (m *mockBankKeeper) BurnCoins(_ context.Context, moduleName string, amt sdk.Coins) error {
	mb := m.mod[moduleName]
	if !mb.IsAllGTE(amt) {
		return fmt.Errorf("burn: module %s has insufficient balance: %s < %s", moduleName, mb, amt)
	}
	m.mod[moduleName] = mb.Sub(amt...)
	m.burned = m.burned.Add(amt...)
	return nil
}

// mockEmissionKeeper is an in-memory emission module: PayWork pays out of a simulated WorkPool.
type mockEmissionKeeper struct {
	pool      uint64            // simulated WorkPool
	avail     uint64            // simulated AvailPool
	paid      map[string]uint64 // total paid per recipient (bech32)
	availPaid map[string]uint64 // total paid as availability rewards
	judgeFees uint64            // judges' fees counted by AddJudgeFees
	failJudge bool              // AddJudgeFees refuses, for the retry path
	// R169: the emission epoch and whether GPU presence is paid, as PresenceEpochBlocks reports them.
	epochBlocks uint64
	gpuPaid     bool
	windowStart uint64 // the last emission epoch, which PresenceWindowStart reports
}

func (m *mockEmissionKeeper) PresenceEpochBlocks(_ context.Context) (uint64, bool, error) {
	return m.epochBlocks, m.gpuPaid, nil
}

func (m *mockEmissionKeeper) PresenceWindowStart(_ context.Context) (uint64, error) {
	return m.windowStart, nil
}

func (m *mockEmissionKeeper) PayWork(_ context.Context, recipient sdk.AccAddress, amt uint64) (uint64, error) {
	if amt > m.pool {
		amt = m.pool
	}
	if amt == 0 {
		return 0, nil
	}
	m.pool -= amt
	if m.paid == nil {
		m.paid = map[string]uint64{}
	}
	m.paid[recipient.String()] += amt
	return amt, nil
}

func (m *mockEmissionKeeper) PayAvail(_ context.Context, recipient sdk.AccAddress, amt uint64) (uint64, error) {
	if amt > m.avail {
		amt = m.avail
	}
	if amt == 0 {
		return 0, nil
	}
	m.avail -= amt
	if m.availPaid == nil {
		m.availPaid = map[string]uint64{}
	}
	m.availPaid[recipient.String()] += amt
	return amt, nil
}

func (m *mockEmissionKeeper) AvailPoolBalance(_ context.Context) (uint64, error) { return m.avail, nil }

// AddJudgeFees records the judges' fees counted on the emission side (epoch 16).
func (m *mockEmissionKeeper) AddJudgeFees(_ context.Context, amt uint64) error {
	if m.failJudge {
		return fmt.Errorf("judge fees refused (bench)")
	}
	m.judgeFees += amt
	return nil
}

// mockModelRegistry is an in-memory registry. Its answers come from the model record's own rules
// (`x/modelregistry/types/model.go`), the functions the real keeper calls, so a test here exercises the
// same activity rules as the chain.
type mockModelRegistry struct {
	models map[string]mrtypes.Model
}

func (m *mockModelRegistry) put(md mrtypes.Model) { m.models[md.Id] = md }

func (m *mockModelRegistry) IsActiveAt(_ context.Context, id string, h int64) (mrtypes.Model, bool) {
	md, ok := m.models[id]
	if !ok || !md.ActiveAt(h) {
		return mrtypes.Model{}, false
	}
	return md, true
}

func (m *mockModelRegistry) UsableForJob(_ context.Context, id string, freeze int64) (mrtypes.Model, bool) {
	md, ok := m.models[id]
	if !ok || !md.UsableForJobAt(freeze) {
		return mrtypes.Model{}, false
	}
	return md, true
}

func (m *mockModelRegistry) GetModel(_ context.Context, id string) (mrtypes.Model, bool) {
	md, ok := m.models[id]
	return md, ok
}

func (m *mockModelRegistry) Declarable(_ context.Context, id string, h int64) bool {
	md, ok := m.models[id]
	return ok && md.DeclarableAt(h)
}

func (m *mockModelRegistry) CurrentOfKind(_ context.Context, kind mrtypes.ModelKind, h int64) (mrtypes.Model, bool) {
	var best mrtypes.Model
	found := false
	for _, md := range m.models {
		if md.Kind != kind || !md.ActiveAt(h) {
			continue
		}
		if !found || md.ActivateHeight > best.ActivateHeight {
			best, found = md, true
		}
	}
	return best, found
}

// testModelSha is the weights digest of the test model `id`.
func testModelSha(id string) string {
	sum := sha256.Sum256([]byte("weights:" + id))
	return hex.EncodeToString(sum[:])
}

// testCompute is the compute configuration of the test model `id`. Its context length is drawn from
// the id, so two test models carry two configurations and a commit checked against the wrong model is
// refused; a bench whose subject is that refusal asserts the two digests differ rather than assuming it.
func testCompute(id string) mrtypes.ComputeConfig {
	sum := sha256.Sum256([]byte("compute:" + id))
	ctxTokens := 1024 + (uint32(sum[0])<<8 | uint32(sum[1]))
	return mrtypes.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", ParallelSlots: 4, ContextTokens: ctxTokens}
}

// testConfigHash is the config_hash a commit on the test model `id` carries.
func testConfigHash(id string) string { return testCompute(id).Digest() }

// testModel is a valid model record of `kind`, active from height 1, whose weights digest is
// testModelSha(id) and whose compute configuration is testCompute(id).
func testModel(id string, kind mrtypes.ModelKind) mrtypes.Model {
	merkle := sha256.Sum256([]byte("merkle:" + id))
	md := mrtypes.Model{
		Id: id, Kind: kind, ParamCount: 8_000_000_000, MinMemMb: 8192, ActivateHeight: 1,
		Engines: []string{"ollama-0.34.4"}, License: "apache-2.0",
		Artifacts: []mrtypes.Artifact{{
			Path: "model.gguf", Sha256: testModelSha(id), SizeBytes: 4 << 30, HfRepo: "org/model",
			HfRevision: strings.Repeat("a", 40), Role: mrtypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Format: "gguf",
			MerkleRoot: hex.EncodeToString(merkle[:]),
		}},
		Compute: testCompute(id),
	}
	if mrtypes.IsWorkKind(kind) {
		md.MinJobFeeUdndr, md.PriceOutPerMtokUdndr, md.PriceInPerMtokUdndr = 1, 1, 1
	}
	return md
}

type fixture struct {
	ctx          context.Context
	keeper       keeper.Keeper
	addressCodec address.Codec
	bank         *mockBankKeeper
	emission     *mockEmissionKeeper
	modelReg     *mockModelRegistry
	authority    string // gov address (bech32), the authority of the gated handlers (manual slash, params)
}

func initFixture(t *testing.T) *fixture {
	t.Helper()
	return initFixtureWithBank(t, nil)
}

// initFixtureWithBank builds the fixture with the keeper's bank wrapped by wrap (nil: the in-memory mock as is).
// The fixture's bank field stays the mock, so the helpers that fund accounts and modules keep working.
func initFixtureWithBank(t *testing.T, wrap func(*mockBankKeeper, corestore.KVStoreService) types.BankKeeper) *fixture {
	t.Helper()
	return initFixtureWithStore(t, nil, wrap)
}

// initFixtureWithStore is initFixtureWithBank with the keeper's store service wrapped by wrapStore (nil: the
// store as is), for the benches that make a write fail. The bank wrapper receives the store unwrapped.
func initFixtureWithStore(t *testing.T, wrapStore func(corestore.KVStoreService) corestore.KVStoreService,
	wrap func(*mockBankKeeper, corestore.KVStoreService) types.BankKeeper) *fixture {
	t.Helper()

	encCfg := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	addressCodec := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())
	storeKey := storetypes.NewKVStoreKey(types.StoreKey)

	storeService := runtime.NewKVStoreService(storeKey)
	ctx := testutil.DefaultContextWithDB(t, storeKey, storetypes.NewTransientStoreKey("transient_test")).Ctx

	authority := authtypes.NewModuleAddress(types.GovModuleName)
	authorityStr, err := addressCodec.BytesToString(authority)
	if err != nil {
		t.Fatalf("authority addr: %v", err)
	}

	bank := newMockBank()
	var keeperBank types.BankKeeper = bank
	if wrap != nil {
		keeperBank = wrap(bank, storeService)
	}
	emission := &mockEmissionKeeper{pool: 1_000_000_000_000, avail: 1_000_000_000_000} // wide pools, so the existing tests are not gated on pool size
	modelReg := &mockModelRegistry{models: map[string]mrtypes.Model{}}
	var keeperStore corestore.KVStoreService = storeService
	if wrapStore != nil {
		keeperStore = wrapStore(storeService)
	}
	k := keeper.NewKeeper(
		keeperStore,
		encCfg.Codec,
		addressCodec,
		authority,
		keeperBank,
		emission,
		modelReg,
	)

	// Initialize params
	if err := k.Params.Set(ctx, keeper.RedundantTestParams()); err != nil {
		t.Fatalf("failed to set params: %v", err)
	}

	return &fixture{
		ctx:          ctx,
		keeper:       k,
		addressCodec: addressCodec,
		bank:         bank,
		emission:     emission,
		modelReg:     modelReg,
		authority:    authorityStr,
	}
}
