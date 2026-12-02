package keeper_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// G125: a bench that injects a store error. The fail-closed branches of a read (a withdrawal of the
// welcome that cannot be read withdraws, a take that cannot be read arms the high audit rate, an admission that
// cannot be read admits nothing) were reached by no bench, so the sabotages that flip them survived (S01 and S04
// of G125). The fixture below is initFixture over a store whose reads under the armed prefixes fail.

var errInjected = errors.New("injected store error")

// storeFaults holds the prefixes whose reads fail. Empty until a bench arms one, so the setup writes and reads
// through the plain store.
type storeFaults struct{ prefixes [][]byte }

func (s *storeFaults) arm(prefix []byte) { s.prefixes = append(s.prefixes, prefix) }

func (s *storeFaults) hit(key []byte) bool {
	for _, p := range s.prefixes {
		if bytes.HasPrefix(key, p) {
			return true
		}
	}
	return false
}

type faultyStoreService struct {
	inner  corestore.KVStoreService
	faults *storeFaults
}

func (s faultyStoreService) OpenKVStore(ctx context.Context) corestore.KVStore {
	return faultyStore{KVStore: s.inner.OpenKVStore(ctx), faults: s.faults}
}

type faultyStore struct {
	corestore.KVStore
	faults *storeFaults
}

func (s faultyStore) Get(key []byte) ([]byte, error) {
	if s.faults.hit(key) {
		return nil, errInjected
	}
	return s.KVStore.Get(key)
}

func (s faultyStore) Has(key []byte) (bool, error) {
	if s.faults.hit(key) {
		return false, errInjected
	}
	return s.KVStore.Has(key)
}

func (s faultyStore) Delete(key []byte) error {
	if s.faults.hit(key) {
		return errInjected
	}
	return s.KVStore.Delete(key)
}

func (s faultyStore) Iterator(start, end []byte) (corestore.Iterator, error) {
	if s.faults.hit(start) {
		return nil, errInjected
	}
	return s.KVStore.Iterator(start, end)
}

func (s faultyStore) ReverseIterator(start, end []byte) (corestore.Iterator, error) {
	if s.faults.hit(start) {
		return nil, errInjected
	}
	return s.KVStore.ReverseIterator(start, end)
}

// initFaultyFixture is initFixture with the keeper over a store whose reads under an armed prefix fail.
func initFaultyFixture(t *testing.T) (*fixture, *storeFaults) {
	t.Helper()
	encCfg := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	addressCodec := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())
	storeKey := storetypes.NewKVStoreKey(types.StoreKey)
	faults := &storeFaults{}
	storeService := faultyStoreService{inner: runtime.NewKVStoreService(storeKey), faults: faults}
	ctx := testutil.DefaultContextWithDB(t, storeKey, storetypes.NewTransientStoreKey("transient_test")).Ctx
	authority := authtypes.NewModuleAddress(types.GovModuleName)
	authorityStr, err := addressCodec.BytesToString(authority)
	require.NoError(t, err)
	bank := newMockBank()
	emission := &mockEmissionKeeper{pool: 1_000_000_000_000, avail: 1_000_000_000_000}
	modelReg := &mockModelRegistry{models: map[string]mrtypes.Model{}}
	k := keeper.NewKeeper(storeService, encCfg.Codec, addressCodec, authority, bank, emission, modelReg)
	require.NoError(t, k.Params.Set(ctx, keeper.RedundantTestParams()))
	return &fixture{ctx: ctx, keeper: k, addressCodec: addressCodec, bank: bank, emission: emission,
		modelReg: modelReg, authority: authorityStr}, faults
}

// The fault is real: a read or a delete under the armed prefix fails, and nothing else does.
func TestTSTheFaultyStoreFailsOnlyUnderItsPrefix(t *testing.T) {
	f, faults := initFaultyFixture(t)
	welcomeAt(f, 9*welcomeDay)
	w := welcomeMiner(t, f, 1, 0)
	faults.arm(types.WelcomeRevokedKey)
	_, err := f.keeper.Miner.Get(f.ctx, w.MinerId)
	require.NoError(t, err)
	err = f.keeper.WelcomeRevoked.Walk(f.ctx, nil, func(collections.Pair[string, string]) (bool, error) { return false, nil })
	require.ErrorIs(t, err, errInjected)
}

// S01: a withdrawal of the welcome that cannot be read withdraws it (stake.go::welcomeRevoked), on the draw and
// on the cover alike.
func TestTSAnUnreadableWithdrawalWithdrawsTheWelcome(t *testing.T) {
	f, faults := initFaultyFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	w := welcomeMiner(t, f, 1, 0)
	g125RequireWelcomed(t, f, p, w.MinerId, "premise: readable")
	faults.arm(types.WelcomeRevokedKey)
	g125RequireWithdrawn(t, f, p, w.MinerId, "the withdrawal cannot be read")
}

// S04: a take that cannot be read arms the high audit rate (audit_sampling.go::welcomeAuditArmed). A welcomed
// primary whose held pay reached H* is audited at the ordinary rate; when its held pay cannot be read, at 10000.
func TestTSAnUnreadableTakeArmsTheHighRate(t *testing.T) {
	f, faults := initFaultyFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	w := welcomeMiner(t, f, 1, 0)
	g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize))
	g125Hold(t, f, p, w, g125HStar())
	id := "take"
	g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, g125Ordinary(r189NewcomerMaxFee), g125Rate(t, f, p, id), "premise: take at H*, the ordinary rate")
	faults.arm(types.UnbondingQueueKey)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, id), "the take cannot be read")
}

// The admission of a welcomed miner (G125) that cannot be read admits nothing: its welcome is
// withheld while the cap is armed.
func TestTSAnUnreadableAdmissionWithholdsTheWelcome(t *testing.T) {
	f, faults := initFaultyFixture(t)
	p, _ := g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 10, 0)
	require.NoError(t, err)
	g125RequireWelcomed(t, f, p, id, "premise: admitted and readable")
	faults.arm([]byte("welcome_admitted/"))
	g125RequireWithdrawn(t, f, p, id, "the admission cannot be read")
}

// A withdrawal under min_stake whose admission cannot be read passes the cap as one without admission does: with
// the window full, it is refused.
func TestTSAnUnreadableAdmissionGatesTheWithdrawal(t *testing.T) {
	f, faults := initFaultyFixture(t)
	g125RegistrationParams(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 200, 0)
	require.NoError(t, err)
	addr, _ := g125SeedAccount(t, f, 200)
	_, err = srv.AddStake(f.ctx, &types.MsgAddStake{Creator: addr, MinerId: id, Amount: r189MinStake})
	require.NoError(t, err)
	g125Farm(t, f, srv, 1, int(r189RegistrationCapPerWindow)-1)
	require.Equal(t, r189RegistrationCapPerWindow, g125WindowCount(t, f), "premise: window full")
	faults.arm([]byte("welcome_admitted/"))
	require.ErrorContains(t, tsUnbond(t, f, srv, 200, r189MinStake), "registration cap reached")
}

// A registration that must clear the id's admission mark and cannot, under a card or staked at min_stake, is
// refused: a mark it failed to remove would outlive the registration (registration_cap.go::admitRegistration).
func TestTSAnUnclearableMarkRefusesTheRegistration(t *testing.T) {
	for _, c := range []struct {
		name  string
		card  bool
		stake uint64
	}{{"under a card", true, 0}, {"staked at min_stake", false, r189MinStake}} {
		t.Run(c.name, func(t *testing.T) {
			f, faults := initFaultyFixture(t)
			_, att := g125RegistrationParams(t, f)
			welcomeAt(f, 9*welcomeDay)
			srv := keeper.NewMsgServerImpl(f.keeper)
			if c.card {
				g125Card(t, f, srv, att, 200, 1)
			}
			faults.arm([]byte("welcome_admitted/"))
			_, err := lateMinerErr(t, f, srv, 200, c.stake)
			require.ErrorContains(t, err, errInjected.Error(), "CreateMiner wraps the store error in its message")
		})
	}
}
