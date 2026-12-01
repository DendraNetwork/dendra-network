package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/server"
	"github.com/cosmos/cosmos-sdk/store/v2/cachekv"
	"github.com/cosmos/cosmos-sdk/store/v2/cachemulti"
	"github.com/cosmos/cosmos-sdk/store/v2/prefix"
	"github.com/cosmos/cosmos-sdk/store/v2/rootmulti"
	snapshottypes "github.com/cosmos/cosmos-sdk/store/v2/snapshots/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil/mock"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	emissionkeeper "github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// These tests drive the shipped PreBlocker and InitChainer through the real application, from a genesis this
// binary builds, and then edit the stored versions where a node could hold another state.

const guardChainID = "epoch-guard-test"

var guardStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// versionsOfEpoch14 is what dendra-testnet stores under epoch 14, before its epoch 15 plan, read on a node with:
// dendrad query upgrade module-versions
var versionsOfEpoch14 = module.VersionMap{
	"06-solomachine": 0, "07-tendermint": 0, "auth": 5, "authz": 2, "bank": 4, "circuit": 1, "consensus": 1,
	"distribution": 3, "emission": 1, "epochs": 1, "evidence": 1, "feegrant": 2, "genutil": 1, "gov": 5,
	"group": 2, "ibc": 8, "interchainaccounts": 3, "jobs": 1, "modelregistry": 1, "nft": 1, "params": 1,
	"runtime": 0, "slashing": 4, "staking": 5, "transfer": 6, "upgrade": 2,
}

// earlierEpochVersions holds the states of dendra-testnet the guard must tell from this binary's. The epoch 15
// plan moved x/jobs from 1 to 2 and nothing else (its handler ran RunMigrations, with one migration).
var earlierEpochVersions = map[string]module.VersionMap{
	"epoch 14": versionsOfEpoch14,
	"epoch 15": withVersion(versionsOfEpoch14, jobstypes.ModuleName, 2),
}

func withVersion(vm module.VersionMap, name string, v uint64) module.VersionMap {
	out := maps.Clone(vm)
	out[name] = v
	return out
}

// requireNewGenesisRefusal checks that err is the guard's refusal, that it names what the state holds, and that it
// names no plan and no release: this binary's epoch is reached from a new genesis only.
func requireNewGenesisRefusal(t *testing.T, err error, holds string) {
	t.Helper()
	require.Error(t, err)
	for _, want := range []string{
		"consensus epoch guard: the chain state holds ",
		holds,
		"; this binary's consensus epoch registers no upgrade plan: a chain reaches it only from a new genesis, and this " +
			"binary applies no block of a state that another epoch's binary wrote.",
		"Read the stored version with: dendrad query upgrade module-versions ",
		// A node that has exited has no RPC to answer that query.
		"A node that has exited answers nothing: add --node and the RPC address of a node that runs, such as the network's",
	} {
		require.ErrorContains(t, err, want)
	}
	for _, never := range []string{"the upgrade plan", "release", "UPGRADE", "upgrade handler is missing"} {
		require.NotContains(t, err.Error(), never)
	}
}

type guardChain struct {
	app    *App
	valSet *cmttypes.ValidatorSet
}

func newGuardAppOn(t *testing.T, db dbm.DB, chainID string, opts simtestutil.AppOptionsMap) *App {
	t.Helper()
	all := simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}
	for k, v := range opts {
		all[k] = v
	}
	return New(log.NewNopLogger(), db, true, all, baseapp.SetChainID(chainID))
}

func newGuardApp(t *testing.T, db dbm.DB) *App {
	t.Helper()
	return newGuardAppOn(t, db, guardChainID, nil)
}

// guardGenesis builds a genesis with this binary: one validator and one funded account. Chains started from
// the same bytes compute the same app hashes.
func guardGenesis(t *testing.T) ([]byte, *cmttypes.ValidatorSet) {
	t.Helper()
	app := newGuardApp(t, dbm.NewMemDB())
	pk, err := mock.NewPV().GetPubKey()
	require.NoError(t, err)
	valSet := cmttypes.NewValidatorSet([]*cmttypes.Validator{cmttypes.NewValidator(pk, 1)})
	key := secp256k1.GenPrivKey()
	acc := authtypes.NewBaseAccount(key.PubKey().Address().Bytes(), key.PubKey(), 0, 0)
	balance := banktypes.Balance{
		Address: acc.GetAddress().String(),
		Coins:   sdk.NewCoins(sdk.NewCoin(sdk.DefaultBondDenom, sdkmath.NewInt(100_000_000_000))),
	}
	// The emission module refuses a genesis whose Reserve its account does not hold.
	reserve := banktypes.Balance{
		Address: authtypes.NewModuleAddress(emissiontypes.ModuleName).String(),
		Coins:   sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewIntFromUint64(emissionkeeper.GenesisReserveU))),
	}
	genesis, err := simtestutil.GenesisStateWithValSet(app.AppCodec(), app.DefaultGenesis(), valSet,
		[]authtypes.GenesisAccount{acc}, balance, reserve)
	require.NoError(t, err)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	return state, valSet
}

func initGuardChain(app *App, chainID string, start time.Time, initialHeight int64, state []byte) error {
	_, err := app.InitChain(&abci.RequestInitChain{
		ChainId:         chainID,
		Time:            start,
		InitialHeight:   initialHeight,
		ConsensusParams: simtestutil.DefaultConsensusParams,
		AppStateBytes:   state,
	})
	return err
}

// startGuardChain runs InitChain on app from state and commits its first block.
func startGuardChain(t *testing.T, app *App, chainID string, start time.Time, state []byte, valSet *cmttypes.ValidatorSet) *guardChain {
	t.Helper()
	require.NoError(t, initGuardChain(app, chainID, start, 1, state))
	c := &guardChain{app: app, valSet: valSet}
	_, err := c.block(1, start)
	require.NoError(t, err, "the first block after a genesis built by this binary")
	c.commit(t)
	return c
}

// newGuardChain starts the application on a genesis built by this binary and commits its first block.
func newGuardChain(t *testing.T, db dbm.DB, start time.Time) *guardChain {
	t.Helper()
	state, valSet := guardGenesis(t)
	return startGuardChain(t, newGuardApp(t, db), guardChainID, start, state, valSet)
}

func (c *guardChain) block(height int64, at time.Time) (*abci.ResponseFinalizeBlock, error) {
	return c.blockOf(height, at, nil)
}

// blockOf finalizes the block of that hash. After propose with the same hash, FinalizeBlock collects the
// optimistic execution; with another hash it aborts it and runs the block again.
func (c *guardChain) blockOf(height int64, at time.Time, hash []byte) (*abci.ResponseFinalizeBlock, error) {
	return c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height:             height,
		Time:               at,
		Hash:               hash,
		NextValidatorsHash: c.valSet.Hash(),
		ProposerAddress:    c.valSet.Proposer.Address,
	})
}

// propose runs ProcessProposal. Above the first block, an accepted proposal starts the block's optimistic
// execution, the path of every block on a live node (app.go enables it).
func (c *guardChain) propose(t *testing.T, height int64, at time.Time, hash []byte) {
	t.Helper()
	rsp, err := c.app.ProcessProposal(&abci.RequestProcessProposal{
		Height:             height,
		Time:               at,
		Hash:               hash,
		NextValidatorsHash: c.valSet.Hash(),
		ProposerAddress:    c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	require.Equal(t, abci.ResponseProcessProposal_ACCEPT, rsp.Status, "ProcessProposal runs before the guard and accepts")
}

func guardHash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func (c *guardChain) commit(t *testing.T) {
	t.Helper()
	_, err := c.app.Commit()
	require.NoError(t, err)
}

// headCtx works on the application's own store: what it writes is read by the next block.
func (c *guardChain) headCtx() sdk.Context {
	h := c.app.LastBlockHeight()
	return c.app.NewUncachedContext(false, cmtproto.Header{Height: h, ChainID: guardChainID}).
		WithHeaderInfo(header.Info{Height: h, ChainID: guardChainID})
}

func (c *guardChain) stored(t *testing.T) module.VersionMap {
	t.Helper()
	vm, err := c.app.UpgradeKeeper.GetModuleVersionMap(c.headCtx())
	require.NoError(t, err)
	return vm
}

// setStoredVersions replaces the stored version map, the entries vm lacks removed.
func (c *guardChain) setStoredVersions(t *testing.T, vm module.VersionMap) {
	t.Helper()
	ctx := c.headCtx()
	store := prefix.NewStore(ctx.KVStore(c.app.GetKey(upgradetypes.StoreKey)), []byte{upgradetypes.VersionMapByte})
	var keys [][]byte
	it := store.Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		keys = append(keys, bytes.Clone(it.Key()))
	}
	require.NoError(t, it.Close())
	for _, k := range keys {
		store.Delete(k)
	}
	require.NoError(t, c.app.UpgradeKeeper.SetModuleVersionMap(ctx, vm))
	require.Equal(t, vm, c.stored(t))
}

// toEpoch stores what a node of an earlier epoch stores.
func (c *guardChain) toEpoch(t *testing.T, epoch string) {
	t.Helper()
	require.Equal(t, uint64(5), c.stored(t)[jobstypes.ModuleName], "premise: a genesis of this binary stores x/jobs at 5")
	vm, ok := earlierEpochVersions[epoch]
	require.True(t, ok, "no versions pinned for %s", epoch)
	c.setStoredVersions(t, vm)
}

func (c *guardChain) schedulePlan(t *testing.T, name string, height int64) {
	t.Helper()
	require.NoError(t, c.app.UpgradeKeeper.ScheduleUpgrade(c.headCtx(), upgradetypes.Plan{Name: name, Height: height}))
}

// toEpoch15AfterItsPlan stores the state dendra-testnet holds after its epoch 15 plan: the versions of that
// epoch and the plan recorded as applied, the record the upgrade module reads at the first block of a process.
// This binary has no handler for that plan, so the test lends one to this application only.
func (c *guardChain) toEpoch15AfterItsPlan(t *testing.T) {
	t.Helper()
	c.toEpoch(t, "epoch 14")
	c.app.UpgradeKeeper.SetUpgradeHandler(UpgradeEpoch15, func(context.Context, upgradetypes.Plan, module.VersionMap) (module.VersionMap, error) {
		return earlierEpochVersions["epoch 15"], nil
	})
	require.NoError(t, c.app.UpgradeKeeper.ApplyUpgrade(c.headCtx(), upgradetypes.Plan{Name: UpgradeEpoch15, Height: c.app.LastBlockHeight()}))
	require.Equal(t, earlierEpochVersions["epoch 15"], c.stored(t))
	last, _, err := c.app.UpgradeKeeper.GetLastCompletedUpgrade(c.headCtx())
	require.NoError(t, err)
	require.Equal(t, UpgradeEpoch15, last, "premise: the state records the epoch 15 plan as applied")
}

// restoreInto takes a snapshot of the last committed state with the store's own snapshotter and restores it
// into a new home, the gesture state sync makes.
func (c *guardChain) restoreInto(t *testing.T) *guardChain {
	t.Helper()
	h := uint64(c.app.LastBlockHeight())
	var chunk bytes.Buffer
	require.NoError(t, c.app.CommitMultiStore().(*rootmulti.Store).Snapshot(h, protoio.NewDelimitedWriter(&chunk)))
	home := newGuardApp(t, dbm.NewMemDB())
	_, err := home.CommitMultiStore().(*rootmulti.Store).Restore(h, snapshottypes.CurrentFormat,
		protoio.NewDelimitedReader(&chunk, 1<<30))
	require.NoError(t, err)
	require.Equal(t, c.app.LastCommitID(), home.LastCommitID(), "the restored home holds the state it was taken from")
	return &guardChain{app: home, valSet: c.valSet}
}

func TestEpochGuardPassesAGenesisOfThisBinary(t *testing.T) {
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	require.Equal(t, c.app.ModuleManager.GetVersionMap(), c.stored(t), "the InitChainer stores this binary's versions")
	_, err := c.block(2, guardStart.Add(time.Second))
	require.NoError(t, err)
}

// The states of earlier epochs, a state of a later epoch and a state with no version are refused at their first
// block, with no plan on chain, and nothing of the refused block reaches the store. Replaces the tests of the
// epoch 14 state with no plan and of the state before the last plan, written when this binary applied that plan.
func TestEpochGuardRefusesEveryStateOfAnotherEpoch(t *testing.T) {
	binary := newGuardApp(t, dbm.NewMemDB()).ModuleManager.GetVersionMap()
	for _, tc := range []struct {
		name   string
		stored module.VersionMap
		holds  string
	}{
		{"epoch 14", earlierEpochVersions["epoch 14"], "module emission at version 1 and this binary runs version 2, module jobs at version 1 and this binary runs version 5"},
		{"epoch 15", earlierEpochVersions["epoch 15"], "module emission at version 1 and this binary runs version 2, module jobs at version 2 and this binary runs version 5"},
		{"a later epoch", withVersion(binary, jobstypes.ModuleName, 6), "module jobs at version 6 and this binary runs version 5"},
		{"no version at all", module.VersionMap{}, "module 06-solomachine at no version and this binary runs version 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newGuardChain(t, dbm.NewMemDB(), guardStart)
			c.setStoredVersions(t, tc.stored)
			_, err := c.app.UpgradeKeeper.GetUpgradePlan(c.headCtx())
			require.ErrorIs(t, err, upgradetypes.ErrNoUpgradePlanFound, "premise: no plan on chain, so the upgrade module checks nothing")

			working := c.app.CommitMultiStore().WorkingHash()
			_, err = c.block(2, guardStart.Add(time.Second))
			requireNewGenesisRefusal(t, err, tc.holds)
			// FinalizeBlock writes a block's state into the store before it answers, and Commit only persists it: an
			// unchanged working hash says that nothing of the refused block reached the store.
			require.Equal(t, working, c.app.CommitMultiStore().WorkingHash(), "nothing of the refused block reaches the store")
		})
	}
}

// What dendra-testnet holds after its epoch 15 plan: a process of this binary started on it reads the plan as
// the last one applied, for which this binary has no handler. The guard refuses first, with its own message,
// not the upgrade module's "upgrade handler is missing".
func TestEpochGuardRefusesTheStateOfEpoch15AfterItsPlan(t *testing.T) {
	db := dbm.NewMemDB()
	c := newGuardChain(t, db, guardStart)
	c.toEpoch15AfterItsPlan(t)
	c.app.CommitMultiStore().Commit() // the epoch 15 state, persisted at height 2

	restarted := &guardChain{app: newGuardApp(t, db), valSet: c.valSet}
	require.False(t, restarted.app.UpgradeKeeper.HasHandler(UpgradeEpoch15), "premise: this binary has no handler for that plan")
	require.Equal(t, int64(2), restarted.app.LastBlockHeight())
	_, err := restarted.block(3, guardStart.Add(time.Second))
	requireNewGenesisRefusal(t, err, "module jobs at version 2 and this binary runs version 5")
}

// Consensus epoch 16 enters by a new genesis, never by a plan on the testnet. The emission model of epoch
// 16 moves x/emission to version 2, so a node of this binary on a state of consensus epoch 15, which holds
// x/emission at 1, stops at its first block instead of computing epoch 16 over it.
func TestEpochGuardRefusesAnEpoch15State(t *testing.T) {
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	epoch15 := c.stored(t)
	epoch15[emissiontypes.ModuleName] = 1
	c.setStoredVersions(t, epoch15)
	_, err := c.block(2, guardStart.Add(time.Second))
	require.ErrorContains(t, err, "the chain state holds module emission at version 1 and this binary runs version 2")
}

// G99: since version 4 the store of x/jobs holds the live-job index (x/jobs/keeper/job_live.go), which the
// walks of the end blocker, the exit guard and every work draw read in place of every job. A state of epoch 16
// written by a binary before it holds x/jobs at 3: jobs and no index, so those walks would see none of the jobs in
// flight. It is refused at its first block, and nothing of the refused block reaches the store.
func TestEpochGuardRefusesAnEpoch16StateWithoutTheLiveJobIndex(t *testing.T) {
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	binary := c.app.ModuleManager.GetVersionMap()
	// What the binary before G99 stores: this binary's versions, x/jobs at 3.
	c.setStoredVersions(t, withVersion(binary, jobstypes.ModuleName, 3))
	working := c.app.CommitMultiStore().WorkingHash()
	_, err := c.block(2, guardStart.Add(time.Second))
	requireNewGenesisRefusal(t, err, "module jobs at version 3 and this binary runs version 5")
	require.Equal(t, working, c.app.CommitMultiStore().WorkingHash(), "nothing of the refused block reaches the store")
}

// F15: since version 5 a primary commit carries answer_hash (field 90 of MsgCreateCommit and Commit), which
// CreateCommit and the genesis import require (x/jobs/types/commit_answer_hash.go::ValidateCommitAnswerHash). A state
// of epoch 16 written by a binary before it holds x/jobs at 4: primary commits with no answer hash, which a juror of
// this binary cannot open, and a network whose other nodes accept a primary commit this binary refuses. It is refused
// at its first block, with the guard's message, not later on an app hash that names no cause, and nothing of the
// refused block reaches the store.
func TestEpochGuardRefusesAnEpoch16StateWithoutTheAnswerHash(t *testing.T) {
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	binary := c.app.ModuleManager.GetVersionMap()
	// What the binary before F15 stores: this binary's versions, x/jobs at 4.
	c.setStoredVersions(t, withVersion(binary, jobstypes.ModuleName, 4))
	working := c.app.CommitMultiStore().WorkingHash()
	_, err := c.block(2, guardStart.Add(time.Second))
	requireNewGenesisRefusal(t, err, "module jobs at version 4 and this binary runs version 5")
	require.Equal(t, working, c.app.CommitMultiStore().WorkingHash(), "nothing of the refused block reaches the store")
}

// The refusal reads the state and the binary only: a restart of the node on its database, a later clock, and
// another node with another validator key and home give the same error.
func TestEpochGuardRefusalIsTheSameOnEveryNodeAndRestart(t *testing.T) {
	db := dbm.NewMemDB()
	a := newGuardChain(t, db, guardStart)
	a.toEpoch(t, "epoch 15")
	a.app.CommitMultiStore().Commit() // the epoch 15 state, persisted at height 2
	_, errA := a.block(3, guardStart.Add(time.Second))
	require.Error(t, errA)

	restarted := &guardChain{app: newGuardApp(t, db), valSet: a.valSet}
	require.Equal(t, int64(2), restarted.app.LastBlockHeight())
	_, errB := restarted.block(3, guardStart.Add(time.Hour))
	require.Error(t, errB)

	b := newGuardChain(t, dbm.NewMemDB(), guardStart.AddDate(5, 0, 0))
	b.toEpoch(t, "epoch 15")
	_, errC := b.block(2, guardStart.AddDate(5, 0, 1))
	require.Error(t, errC)

	require.Equal(t, errA.Error(), errB.Error(), "a restart replays the block and stops with the same error")
	require.Equal(t, errA.Error(), errC.Error(), "another node, key and clock: the same error")
	requireNewGenesisRefusal(t, errA, "module jobs at version 2")
}

// A live node runs each block as an optimistic execution started by ProcessProposal, in a goroutine that
// recovers nothing. The refusal comes back from FinalizeBlock as an error, nothing of the block reaches the
// store, and a restart, which replays the block without optimistic execution, gives the same error.
func TestEpochGuardRefusesUnderOptimisticExecution(t *testing.T) {
	db := dbm.NewMemDB()
	c := newGuardChain(t, db, guardStart)
	c.toEpoch(t, "epoch 15")
	c.app.CommitMultiStore().Commit() // the epoch 15 state, persisted at height 2
	at := guardStart.Add(time.Second)
	hash := guardHash("block 3")
	working := c.app.CommitMultiStore().WorkingHash()

	c.propose(t, 3, at, hash)
	var err error
	require.NotPanics(t, func() { _, err = c.blockOf(3, at, hash) })
	requireNewGenesisRefusal(t, err, "module jobs at version 2")
	require.Equal(t, working, c.app.CommitMultiStore().WorkingHash(), "nothing of the refused block reaches the store")

	restarted := &guardChain{app: newGuardApp(t, db), valSet: c.valSet}
	require.Equal(t, int64(2), restarted.app.LastBlockHeight())
	_, replayErr := restarted.blockOf(3, at, hash)
	require.Error(t, replayErr)
	require.Equal(t, err.Error(), replayErr.Error())
}

// An epoch 14 state with the epoch 15 plan pending, at the plan's height and before it: the guard refuses the
// block before the upgrade module reads the plan, so the node stops with the guard's message, not with the upgrade
// module's message that the plan is needed, and the upgrade module writes no upgrade-info.json into the home. The plan stays pending and no plan
// is recorded as done. Replaces the test of the plan's height letting the block through, written when this binary
// applied that plan.
func TestEpochGuardRefusesAPendingPlanOfAnEarlierEpoch(t *testing.T) {
	for _, planHeight := range []int64{2, 3} {
		t.Run(fmt.Sprintf("plan at height %d, block 2", planHeight), func(t *testing.T) {
			c := newGuardChain(t, dbm.NewMemDB(), guardStart)
			c.toEpoch(t, "epoch 14")
			c.schedulePlan(t, UpgradeEpoch15, planHeight)
			working := c.app.CommitMultiStore().WorkingHash()

			_, err := c.block(2, guardStart.Add(time.Second))
			requireNewGenesisRefusal(t, err, "module jobs at version 1 and this binary runs version 5")
			require.Equal(t, working, c.app.CommitMultiStore().WorkingHash(), "nothing of the refused block reaches the store")
			info, err := c.app.UpgradeKeeper.ReadUpgradeInfoFromDisk()
			require.NoError(t, err)
			require.Empty(t, info.Name, "the upgrade module wrote no upgrade-info.json: the guard refused before it read the plan")
			plan, err := c.app.UpgradeKeeper.GetUpgradePlan(c.headCtx())
			require.NoError(t, err)
			require.Equal(t, UpgradeEpoch15, plan.Name, "the plan stays pending")
			done, err := c.app.UpgradeKeeper.GetDoneHeight(c.headCtx(), UpgradeEpoch15)
			require.NoError(t, err)
			require.Zero(t, done)
		})
	}
}

// At the height of a pending plan of an earlier epoch, a node that runs the block optimistically, a node whose
// optimistic execution was aborted by a later round, and a node that replays the block give the same refusal,
// and none writes the block into the store. Replaces the test of their app hashes agreeing at the plan's height,
// written when this binary applied that plan.
func TestEpochGuardRefusesThePlanHeightUnderOptimisticExecutionAndReplay(t *testing.T) {
	state, valSet := guardGenesis(t)
	atPlan := func() *guardChain {
		c := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, valSet)
		c.toEpoch(t, "epoch 14")
		c.schedulePlan(t, UpgradeEpoch15, 2)
		return c
	}
	at := guardStart.Add(time.Second)
	hash := guardHash("block 2")

	replay := atPlan()
	working := replay.app.CommitMultiStore().WorkingHash()
	_, e1 := replay.blockOf(2, at, hash)
	require.Equal(t, working, replay.app.CommitMultiStore().WorkingHash())

	optimistic := atPlan()
	optimistic.propose(t, 2, at, hash)
	var e2 error
	require.NotPanics(t, func() { _, e2 = optimistic.blockOf(2, at, hash) })
	require.Equal(t, working, optimistic.app.CommitMultiStore().WorkingHash())

	aborted := atPlan()
	aborted.propose(t, 2, at, guardHash("round 0"))
	aborted.propose(t, 2, at, guardHash("round 1"))
	_, e3 := aborted.blockOf(2, at, hash)
	require.Equal(t, working, aborted.app.CommitMultiStore().WorkingHash())

	requireNewGenesisRefusal(t, e1, "module jobs at version 1")
	require.Error(t, e2)
	require.Error(t, e3)
	require.Equal(t, e1.Error(), e2.Error(), "optimistic execution and replay give the same refusal at the plan's height")
	require.Equal(t, e1.Error(), e3.Error(), "an aborted optimistic execution and replay give the same refusal")
}

// A plan skipped with --unsafe-skip-upgrades on this binary: the guard refuses the state before the upgrade
// module clears the plan, at the plan's height, and the message names no release to stay on. Replaces the test
// of the message naming the release a skipping network stays on, written when this binary applied that plan.
func TestEpochGuardOnAPlanSkippedByThisBinary(t *testing.T) {
	db := dbm.NewMemDB()
	c := newGuardChain(t, db, guardStart)
	c.toEpoch(t, "epoch 14")
	c.schedulePlan(t, UpgradeEpoch15, 3)
	c.app.CommitMultiStore().Commit() // height 2 as the epoch 14 release committed it, the plan pending at 3

	skipping := &guardChain{
		app:    newGuardAppOn(t, db, guardChainID, simtestutil.AppOptionsMap{server.FlagUnsafeSkipUpgrades: []int{3}}),
		valSet: c.valSet,
	}
	require.True(t, skipping.app.UpgradeKeeper.IsSkipHeight(3), "premise: the option reaches the upgrade module")
	_, err := skipping.block(3, guardStart.Add(time.Second))
	requireNewGenesisRefusal(t, err, "module jobs at version 1")
	require.NotContains(t, err.Error(), "--unsafe-skip-upgrades")
}

// A home synchronized from a snapshot of this binary's state passes and computes what its source does; a home
// synchronized from a snapshot of an epoch 15 state is refused at its first block, as its source would be.
// Replaces the test of a snapshot taken after the plan, written when this binary applied that plan.
func TestEpochGuardOnAStateSyncedHome(t *testing.T) {
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	_, err := c.block(2, guardStart.Add(time.Second))
	require.NoError(t, err)
	c.commit(t)
	home := c.restoreInto(t)
	require.Equal(t, uint64(5), home.stored(t)[jobstypes.ModuleName])
	at := guardStart.Add(2 * time.Second)
	want, err := c.block(3, at)
	require.NoError(t, err)
	got, err := home.block(3, at)
	require.NoError(t, err, "a home synchronized from a state of this binary passes")
	require.Equal(t, want.AppHash, got.AppHash)

	old := newGuardChain(t, dbm.NewMemDB(), guardStart)
	old.toEpoch(t, "epoch 15")
	old.app.CommitMultiStore().Commit()
	oldHome := old.restoreInto(t)
	_, err = oldHome.block(oldHome.app.LastBlockHeight()+1, at)
	requireNewGenesisRefusal(t, err, "module jobs at version 2")
}

// On a block of this binary's state the shipped PreBlocker does what the modules' PreBlock does: same response,
// same events, same gas on the block's meter, no write. A counting store sees the guard's reads, so a write would
// show. At the height of a pending plan of an earlier epoch the shipped PreBlocker refuses with no write, where
// the modules' PreBlock alone stops on the upgrade module's message that the plan is needed: the guard reads
// first. Replaces the half that kept the reload of the consensus parameters at the plan's height, written when
// this binary applied that plan.
func TestEpochGuardChangesNothingOnABlockOfThisBinary(t *testing.T) {
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	shippedPreBlocker := func(ctx sdk.Context) (*sdk.ResponsePreBlock, error) {
		// The one FinalizeBlock calls; runtime.App's own PreBlocker method is the modules' only.
		return c.app.BaseApp.PreBlocker()(ctx, &abci.RequestFinalizeBlock{Height: 2})
	}
	shipped := c.preBlockRun(t, 2, shippedPreBlocker)
	modules := c.preBlockRun(t, 2, c.app.ModuleManager.PreBlock)
	require.NoError(t, shipped.err)
	require.NoError(t, modules.err)
	require.Equal(t, modules.rsp, shipped.rsp)
	require.Equal(t, modules.events, shipped.events)
	require.Equal(t, modules.gas, shipped.gas, "the guard meters its reads on a gas meter of its own")
	require.Zero(t, modules.writes)
	require.Zero(t, shipped.writes, "the guard writes nothing")
	require.Greater(t, shipped.reads, modules.reads, "the counting store sees the guard's reads")
	// Control: the counting store sees a read and a write, so the counts above are measured.
	control := c.preBlockRun(t, 2, func(ctx sdk.Context) (*sdk.ResponsePreBlock, error) {
		store := ctx.KVStore(c.app.GetKey(upgradetypes.StoreKey))
		_ = store.Get([]byte("guard-control-read"))
		store.Set([]byte("guard-control"), []byte{1})
		return nil, nil
	})
	require.Equal(t, 1, control.reads, "premise: one read made by the run is counted once")
	require.Equal(t, 1, control.writes, "premise: one write made by the run is counted once")

	c.toEpoch(t, "epoch 14")
	c.schedulePlan(t, UpgradeEpoch15, 2)
	atPlan := c.preBlockRun(t, 2, shippedPreBlocker)
	requireNewGenesisRefusal(t, atPlan.err, "module jobs at version 1")
	require.Nil(t, atPlan.rsp)
	require.Zero(t, atPlan.writes, "the refusal writes nothing")
	alone := c.preBlockRun(t, 2, c.app.ModuleManager.PreBlock)
	require.ErrorContains(t, alone.err, fmt.Sprintf("UPGRADE %q "+upgradeNeededWord, UpgradeEpoch15),
		"premise: without the guard first, the upgrade module stops the node on a message that does not name the cause")
}

// The exact text of the upgrade module when a plan is due and no handler is registered ends with this word, in
// capitals.
const upgradeNeededWord = "NEEDED"

type preBlockResult struct {
	rsp           *sdk.ResponsePreBlock
	err           error
	events        sdk.Events
	gas           storetypes.Gas
	reads, writes int
}

// preBlockRun runs f on a branch of the state two cache levels deep. Between the two levels a counting store sees
// every read that misses the inner level and every write the inner level hands down when it is written; the outer
// level is dropped. It replaces the store trace, which SDK v0.54 removed (cosmos-sdk #26061).
func (c *guardChain) preBlockRun(t *testing.T, height int64,
	f func(sdk.Context) (*sdk.ResponsePreBlock, error),
) preBlockResult {
	t.Helper()
	outer := c.app.CommitMultiStore().CacheMultiStore()
	var reads, writes int
	stores := map[storetypes.StoreKey]storetypes.CacheWrapper{}
	for _, key := range c.app.GetStoreKeys() {
		stores[key] = countingStore{KVStore: outer.GetKVStore(key), reads: &reads, writes: &writes}
	}
	require.NotEmpty(t, stores)
	inner := cachemulti.NewFromKVStore(stores)
	ctx := sdk.NewContext(inner, cmtproto.Header{Height: height, ChainID: guardChainID}, false, log.NewNopLogger()).
		WithHeaderInfo(header.Info{Height: height, ChainID: guardChainID}).
		WithEventManager(sdk.NewEventManager())
	rsp, err := f(ctx)
	inner.Write()
	return preBlockResult{rsp: rsp, err: err, events: ctx.EventManager().Events(), gas: ctx.GasMeter().GasConsumed(),
		reads: reads, writes: writes}
}

// countingStore counts what passes through it: a read of a key or of an iterator's key or value, and a write or a
// delete. Its own branch is a cache over it, so the writes of that branch reach it when the branch is written.
type countingStore struct {
	storetypes.KVStore
	reads, writes *int
}

func (s countingStore) Get(key []byte) []byte           { *s.reads++; return s.KVStore.Get(key) }
func (s countingStore) Has(key []byte) bool             { *s.reads++; return s.KVStore.Has(key) }
func (s countingStore) Set(key, value []byte)           { *s.writes++; s.KVStore.Set(key, value) }
func (s countingStore) Delete(key []byte)               { *s.writes++; s.KVStore.Delete(key) }
func (s countingStore) CacheWrap() storetypes.CacheWrap { return cachekv.NewStore(s) }

func (s countingStore) Iterator(start, end []byte) storetypes.Iterator {
	return countingIterator{Iterator: s.KVStore.Iterator(start, end), reads: s.reads}
}

func (s countingStore) ReverseIterator(start, end []byte) storetypes.Iterator {
	return countingIterator{Iterator: s.KVStore.ReverseIterator(start, end), reads: s.reads}
}

type countingIterator struct {
	storetypes.Iterator
	reads *int
}

func (it countingIterator) Key() []byte   { *it.reads++; return it.Iterator.Key() }
func (it countingIterator) Value() []byte { *it.reads++; return it.Iterator.Value() }

func TestEpochGuardDecision(t *testing.T) {
	binary := module.VersionMap{jobstypes.ModuleName: 3, "bank": 4, "emission": 1}
	for _, tc := range []struct {
		name   string
		stored module.VersionMap
		says   []string // empty: the state passes
	}{
		{"epoch 14 state", module.VersionMap{jobstypes.ModuleName: 1, "bank": 4, "emission": 1},
			[]string{"holds module jobs at version 1 and this binary runs version 3;"}},
		{"epoch 15 state", module.VersionMap{jobstypes.ModuleName: 2, "bank": 4, "emission": 1},
			[]string{"holds module jobs at version 2 and this binary runs version 3;"}},
		{"no entry for jobs", module.VersionMap{"bank": 4, "emission": 1}, []string{"module jobs at no version"}},
		{"an entry at 0", module.VersionMap{jobstypes.ModuleName: 0, "bank": 4, "emission": 1}, []string{"module jobs at version 0"}},
		{"another module below", module.VersionMap{jobstypes.ModuleName: 3, "bank": 3, "emission": 1},
			[]string{"holds module bank at version 3 and this binary runs version 4;", "module-versions bank"}},
		{"another module absent", module.VersionMap{jobstypes.ModuleName: 3, "bank": 4},
			[]string{"holds module emission at no version and this binary runs version 1;"}},
		{"two modules below, in the order of their names", module.VersionMap{jobstypes.ModuleName: 1, "bank": 3, "emission": 1},
			[]string{"holds module bank at version 3 and this binary runs version 4, module jobs at version 1 and this binary runs version 3;",
				"module-versions bank"}},
		{"empty map", module.VersionMap{}, []string{"holds module bank at no version"}},
		// A state of a later epoch: no binary of this epoch wrote it.
		{"later state", module.VersionMap{jobstypes.ModuleName: 4, "bank": 4, "emission": 1},
			[]string{"holds module jobs at version 4 and this binary runs version 3;"}},
		{"another module above", module.VersionMap{jobstypes.ModuleName: 3, "bank": 5, "emission": 1},
			[]string{"holds module bank at version 5 and this binary runs version 4;"}},
		{"this binary's state", module.VersionMap{jobstypes.ModuleName: 3, "bank": 4, "emission": 1}, nil},
		{"a module this binary does not run", module.VersionMap{jobstypes.ModuleName: 3, "bank": 4, "emission": 1, "nft": 1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := epochGuard(tc.stored, binary)
			if len(tc.says) == 0 {
				require.NoError(t, err)
				return
			}
			for _, s := range tc.says {
				require.ErrorContains(t, err, s)
			}
			require.ErrorContains(t, err, "this binary's consensus epoch registers no upgrade plan: a chain reaches it only from a new genesis")
			require.NotContains(t, err.Error(), "the upgrade plan")
			require.NotContains(t, err.Error(), "release")
		})
	}
	require.ErrorContains(t, epochGuard(module.VersionMap{jobstypes.ModuleName: 3}, module.VersionMap{}),
		"this binary registers no module version")

	// A module this binary runs at version 0 (runtime, 06-solomachine and 07-tendermint) has an entry at 0 in the
	// state of a chain that ran this binary's InitChainer; a state without that entry is refused.
	withZero := module.VersionMap{jobstypes.ModuleName: 3, "runtime": 0}
	require.ErrorContains(t, epochGuard(module.VersionMap{jobstypes.ModuleName: 3}, withZero),
		"holds module runtime at no version and this binary runs version 0;")
	require.NoError(t, epochGuard(module.VersionMap{jobstypes.ModuleName: 3, "runtime": 0}, withZero))
}

// The PreBlocker refuses a block when the stored versions cannot be read: a state whose versions are not read is
// not shown to be at this binary's epoch. The upgrade keeper's reader fails only on an invalid store iterator, so
// a reader that fails stands in for it here.
func TestEpochGuardRefusesWhenTheStoredVersionsCannotBeRead(t *testing.T) {
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	binary := c.app.ModuleManager.GetVersionMap()
	unread := errors.New("invalid iterator")
	for _, got := range []module.VersionMap{nil, binary} {
		err := refuseStoredVersions(c.headCtx(), func(context.Context) (module.VersionMap, error) { return got, unread }, binary)
		require.ErrorIs(t, err, unread)
		require.ErrorContains(t, err, "consensus epoch guard: reading the stored module versions")
	}
	require.NoError(t, refuseStoredVersions(c.headCtx(), c.app.UpgradeKeeper.GetModuleVersionMap, binary),
		"the upgrade keeper's reader on a state of this binary")
}

// This binary's epoch is reached from a new genesis only, so it registers no plan, and the guard reads the
// versions before the modules' PreBlock, where a plan's handler would write them. The epoch 15 plan cannot come
// back: its handler's RunMigrations stops on the missing x/jobs step from 2 to 3. An epoch that registers a plan
// again moves the guard after the PreBlock at that plan's height, and rewrites this test. Replaces the tests of the
// message naming the last plan and of the last plan moving a version, written when this binary applied that plan.
func TestEpochGuardBinaryRegistersNoPlan(t *testing.T) {
	require.Empty(t, upgradePlans, "an upgrade plan needs the guard after the modules' PreBlock at its height")
	c := newGuardChain(t, dbm.NewMemDB(), guardStart)
	require.False(t, c.app.UpgradeKeeper.HasHandler(UpgradeEpoch15), "the epoch 15 plan has no handler in this binary")
	require.Equal(t, uint64(5), c.app.ModuleManager.GetVersionMap()[jobstypes.ModuleName])
	_, err := c.app.ModuleManager.RunMigrations(c.headCtx(), c.app.Configurator(), earlierEpochVersions["epoch 15"])
	require.ErrorContains(t, err, "no migration found for module jobs from version 2 to version 3")
}

// The genesis dendra-testnet started from, as the network serves it (curl -s
// https://testnet-api.dendranetwork.com/genesis.json, fields chain_id and genesis_time).
var servedEpoch14Genesis = struct {
	chainID string
	at      time.Time
}{"dendra-testnet", time.Date(2026, time.October, 6, 23, 25, 57, 565805212, time.UTC)}

// genesisRefusal is what the refusal at InitChain says, whether the file is the genesis itself or a zero-height
// export of that chain.
var genesisRefusal = []string{
	"consensus epoch guard: this genesis carries the chain id dendra-testnet and the genesis time that network started from at epoch 14",
	fmt.Sprintf("before the upgrade plan %q", UpgradeEpoch15),
	"It is that genesis, or an export of that chain at zero height, which keeps both fields (dendrad export --for-zero-height)",
	"This binary's consensus epoch registers no upgrade plan and runs no state of that network: a node of that network runs that network's release",
	"A chain restarted from a zero-height export takes a new genesis_time and an empty data directory",
}

func requireGenesisRefusal(t *testing.T, err error, msgAndArgs ...any) {
	t.Helper()
	for _, want := range genesisRefusal {
		require.ErrorContains(t, err, want, msgAndArgs...)
	}
	for _, never := range []string{"v0.2", "state sync", "replay the history"} {
		require.NotContains(t, err.Error(), never, msgAndArgs...)
	}
}

// This binary refuses to run the epoch 14 history of dendra-testnet from its genesis, at InitChain, before the
// InitChainer stores this binary's versions over that state. The refusal reads the chain id, the genesis time
// and the initial height: another chain id, another genesis time, or an export of that chain at a height
// (initial height that height plus one), starts.
func TestEpochGuardRefusesTheGenesisDendraTestnetStartedFrom(t *testing.T) {
	g := servedEpoch14Genesis
	state, valSet := guardGenesis(t)

	// Initial height 0, as a zero-height export writes it, is read as 1 by genesis loading and by baseapp.
	for _, initial := range []int64{1, 0} {
		err := initGuardChain(newGuardAppOn(t, dbm.NewMemDB(), g.chainID, nil), g.chainID, g.at, initial, state)
		requireGenesisRefusal(t, err, "initial height %d", initial)
	}

	c := startGuardChain(t, newGuardAppOn(t, dbm.NewMemDB(), g.chainID, nil), g.chainID, g.at.Add(time.Nanosecond), state, valSet)
	require.Equal(t, c.app.ModuleManager.GetVersionMap(), c.stored(t), "a new genesis of the same name starts")
	require.NoError(t, initGuardChain(newGuardAppOn(t, dbm.NewMemDB(), "dendra-other", nil), "dendra-other", g.at, 1, state),
		"another chain id with the same genesis time starts")
	for _, initial := range []int64{2, 10} {
		require.NoError(t, initGuardChain(newGuardAppOn(t, dbm.NewMemDB(), g.chainID, nil), g.chainID, g.at, initial, state),
			"an export of that chain at a height starts at initial height %d", initial)
	}
}

// A zero-height export (dendrad export --for-zero-height) keeps the chain id and the genesis time of the node's
// genesis file and writes initial height 0 (cosmos-sdk server/export.go), which genesis loading reads as 1. An
// export of dendra-testnet is therefore refused as its genesis is, even when the exported state is this binary's.
// The same export with a new genesis time starts.
func TestEpochGuardRefusesAZeroHeightExportOfDendraTestnet(t *testing.T) {
	g := servedEpoch14Genesis
	state, valSet := guardGenesis(t)
	src := &guardChain{app: newGuardAppOn(t, dbm.NewMemDB(), g.chainID, nil), valSet: valSet}
	require.NoError(t, initGuardChain(src.app, g.chainID, g.at, 2, state))
	_, err := src.block(2, g.at.Add(time.Second))
	require.NoError(t, err)
	src.commit(t)
	require.Equal(t, src.app.ModuleManager.GetVersionMap(), src.stored(t), "premise: a state of this binary")

	exported, err := src.app.ExportAppStateAndValidators(true, nil, nil)
	require.NoError(t, err)
	require.Equal(t, int64(0), exported.Height, "premise: a zero-height export")
	// The file dendrad export writes, then read the way a node reads its genesis file.
	written := func(at time.Time) *cmttypes.GenesisDoc {
		ag := genutiltypes.NewAppGenesisWithVersion(g.chainID, exported.AppState)
		ag.GenesisTime = at
		ag.InitialHeight = exported.Height
		ag.Consensus = genutiltypes.NewConsensusGenesis(exported.ConsensusParams, exported.Validators)
		require.NoError(t, ag.ValidateAndComplete())
		doc, err := ag.ToGenesisDoc()
		require.NoError(t, err)
		require.NoError(t, doc.ValidateAndComplete())
		return doc
	}

	doc := written(g.at)
	require.Equal(t, int64(1), doc.InitialHeight, "initial height 0 is read as 1")
	err = initGuardChain(newGuardAppOn(t, dbm.NewMemDB(), doc.ChainID, nil), doc.ChainID, doc.GenesisTime, doc.InitialHeight, doc.AppState)
	requireGenesisRefusal(t, err)

	doc = written(g.at.Add(time.Second))
	c := &guardChain{app: newGuardAppOn(t, dbm.NewMemDB(), doc.ChainID, nil), valSet: valSet}
	require.NoError(t, initGuardChain(c.app, doc.ChainID, doc.GenesisTime, doc.InitialHeight, doc.AppState),
		"the export with a new genesis time starts")
	_, err = c.block(1, doc.GenesisTime.Add(time.Second))
	require.NoError(t, err, "and its first block passes the epoch guard: the exported state is this binary's")
}
