package app

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	"github.com/cosmos/cosmos-sdk/store/v2"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	simulationtypes "github.com/cosmos/cosmos-sdk/types/simulation"
	authzkeeper "github.com/cosmos/cosmos-sdk/x/authz/keeper"
	"github.com/cosmos/cosmos-sdk/x/feegrant"
	"github.com/cosmos/cosmos-sdk/x/simulation"
	simcli "github.com/cosmos/cosmos-sdk/x/simulation/client/cli"
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

const (
	SimAppChainID = "dendra-simapp"
)

var FlagEnableStreamingValue bool

// Get flags every time the simulator is run
func init() {
	simcli.GetSimulatorFlags()
	// The flag defaults to the clock; the default is a fixed instant so that two runs of one tree agree (G114).
	// -GenesisTime on the command line still overrides it.
	simcli.FlagGenesisTimeValue = simPinnedGenesisTime
	flag.BoolVar(&FlagEnableStreamingValue, "EnableStreaming", false, "Enable streaming service")
}

// fauxMerkleModeOpt returns a BaseApp option to use a dbStoreAdapter instead of
// an IAVLStore for faster simulation speed.
func fauxMerkleModeOpt(bapp *baseapp.BaseApp) {
	bapp.SetFauxMerkleMode()
}

// interBlockCacheOpt returns a BaseApp option function that sets the persistent
// inter-block write-through cache.
func interBlockCacheOpt() func(*baseapp.BaseApp) {
	return baseapp.SetInterBlockCache(store.NewCommitKVStoreCacheManager())
}

// BenchmarkSimulation runs the chain simulation.
// Run it with the ignite command:
// `ignite chain simulate -v --numBlocks 200 --blockSize 50`
// or as a Go benchmark:
// `go test -benchmem -run=^$ -bench ^BenchmarkSimulation ./app -NumBlocks=200 -BlockSize 50 -Commit=true -Verbose=true -Enabled=true`
func BenchmarkSimulation(b *testing.B) {
	simcli.FlagSeedValue = time.Now().Unix()
	simcli.FlagVerboseValue = true
	simcli.FlagCommitValue = true
	simcli.FlagEnabledValue = true

	config := simcli.NewConfigFromFlags()
	config.ChainID = SimAppChainID

	db, dir, logger, skip, err := simtestutil.SetupSimulation(config, "leveldb-app-sim", "Simulation", simcli.FlagVerboseValue, simcli.FlagEnabledValue)
	if skip {
		b.Skip("skipping application simulation")
	}
	require.NoError(b, err, "simulation setup failed")

	defer func() {
		require.NoError(b, db.Close())
		require.NoError(b, os.RemoveAll(dir))
	}()

	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = DefaultNodeHome

	bApp := New(logger, db, true, appOptions, fauxMerkleModeOpt, baseapp.SetChainID(SimAppChainID))
	require.Equal(b, Name, bApp.Name())

	// run randomized simulation
	_, simParams, simErr := simulation.SimulateFromSeed(
		b,
		os.Stdout,
		bApp.BaseApp,
		simAppStateFn(bApp),
		simulationtypes.RandomAccounts,
		simtestutil.BuildSimulationOperations(bApp, bApp.AppCodec(), config, bApp.TxConfig()),
		BlockedAddresses(),
		config,
		bApp.AppCodec(),
	)

	// export state and simParams before the simulation error is checked
	err = simtestutil.CheckExportSimulation(bApp, config, simParams)
	require.NoError(b, err)
	require.NoError(b, simErr)

	if config.Commit {
		simtestutil.PrintStats(db)
	}
}

func TestFullAppSimulation(t *testing.T) {
	config := simcli.NewConfigFromFlags()
	config.ChainID = SimAppChainID

	db, dir, logger, skip, err := simtestutil.SetupSimulation(config, "leveldb-app-sim", "Simulation", simcli.FlagVerboseValue, simcli.FlagEnabledValue)
	if skip {
		t.Skip("skipping application simulation")
	}
	require.NoError(t, err, "simulation setup failed")

	defer func() {
		require.NoError(t, db.Close())
		require.NoError(t, os.RemoveAll(dir))
	}()

	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = DefaultNodeHome

	app := New(logger, db, true, appOptions, fauxMerkleModeOpt, baseapp.SetChainID(SimAppChainID))
	if !simcli.FlagSigverifyTxValue {
		app.SetNotSigverifyTx()
	}
	require.Equal(t, "dendra", app.Name())

	// run randomized simulation
	_, simParams, simErr := simulation.SimulateFromSeed(
		t,
		os.Stdout,
		app.BaseApp,
		simAppStateFn(app),
		simulationtypes.RandomAccounts,
		simtestutil.BuildSimulationOperations(app, app.AppCodec(), config, app.TxConfig()),
		BlockedAddresses(),
		config,
		app.AppCodec(),
	)

	// export state and simParams before the simulation error is checked
	err = simtestutil.CheckExportSimulation(app, config, simParams)
	require.NoError(t, err)
	require.NoError(t, simErr)

	if config.Commit {
		simtestutil.PrintStats(db)
	}
}

func TestAppImportExport(t *testing.T) {
	config := simcli.NewConfigFromFlags()
	config.ChainID = SimAppChainID

	db, dir, logger, skip, err := simtestutil.SetupSimulation(config, "leveldb-app-sim", "Simulation", simcli.FlagVerboseValue, simcli.FlagEnabledValue)
	if skip {
		t.Skip("skipping application import/export simulation")
	}
	require.NoError(t, err, "simulation setup failed")

	defer func() {
		require.NoError(t, db.Close())
		require.NoError(t, os.RemoveAll(dir))
	}()

	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = DefaultNodeHome

	bApp := New(logger, db, true, appOptions, fauxMerkleModeOpt, baseapp.SetChainID(SimAppChainID))
	require.Equal(t, Name, bApp.Name())

	// Run randomized simulation
	_, simParams, simErr := simulation.SimulateFromSeed(
		t,
		os.Stdout,
		bApp.BaseApp,
		simAppStateFn(bApp),
		simulationtypes.RandomAccounts,
		simtestutil.BuildSimulationOperations(bApp, bApp.AppCodec(), config, bApp.TxConfig()),
		BlockedAddresses(),
		config,
		bApp.AppCodec(),
	)

	// export state and simParams before the simulation error is checked
	err = simtestutil.CheckExportSimulation(bApp, config, simParams)
	require.NoError(t, err)
	require.NoError(t, simErr)

	if config.Commit {
		simtestutil.PrintStats(db)
	}

	fmt.Printf("exporting genesis...\n")

	exported, err := bApp.ExportAppStateAndValidators(false, []string{}, []string{})
	require.NoError(t, err)

	fmt.Printf("importing genesis...\n")

	newDB, newDir, _, _, err := simtestutil.SetupSimulation(config, "leveldb-app-sim-2", "Simulation-2", simcli.FlagVerboseValue, simcli.FlagEnabledValue)
	require.NoError(t, err, "simulation setup failed")

	defer func() {
		require.NoError(t, newDB.Close())
		require.NoError(t, os.RemoveAll(newDir))
	}()

	newApp := New(log.NewNopLogger(), newDB, true, appOptions, fauxMerkleModeOpt, baseapp.SetChainID(SimAppChainID))
	require.Equal(t, Name, newApp.Name())

	var genesisState GenesisState
	err = json.Unmarshal(exported.AppState, &genesisState)
	require.NoError(t, err)

	ctxA := bApp.NewContextLegacy(true, cmtproto.Header{Height: bApp.LastBlockHeight()})
	ctxB := newApp.NewContextLegacy(true, cmtproto.Header{Height: bApp.LastBlockHeight()})
	_, err = newApp.ModuleManager.InitGenesis(ctxB, bApp.AppCodec(), genesisState)

	if err != nil {
		if strings.Contains(err.Error(), "validator set is empty after InitGenesis") {
			logger.Info("Skipping simulation as all validators have been unbonded")
			logger.Info("err", err, "stacktrace", string(debug.Stack()))
			return
		}
	}
	require.NoError(t, err)
	err = newApp.StoreConsensusParams(ctxB, exported.ConsensusParams)
	require.NoError(t, err)
	fmt.Printf("comparing stores...\n")

	// skip certain prefixes
	skipPrefixes := map[string][][]byte{
		upgradetypes.StoreKey: {
			[]byte{upgradetypes.VersionMapByte},
		},
		stakingtypes.StoreKey: {
			stakingtypes.UnbondingQueueKey, stakingtypes.RedelegationQueueKey, stakingtypes.ValidatorQueueKey,
			stakingtypes.HistoricalInfoKey, stakingtypes.UnbondingIDKey, stakingtypes.UnbondingIndexKey,
			stakingtypes.UnbondingTypeKey, stakingtypes.ValidatorUpdatesKey,
		},
		authzkeeper.StoreKey:   {authzkeeper.GrantQueuePrefix},
		feegrant.StoreKey:      {feegrant.FeeAllowanceQueueKeyPrefix},
		slashingtypes.StoreKey: {slashingtypes.ValidatorMissedBlockBitmapKeyPrefix},

		// The two anchors re-armed at import are the only legitimate divergence of `jobs`.
		//
		// `MinerRegisteredHeight` and `JobPoolFreezeHeight` are not
		// exported: `InitGenesis` sets them again at the import height. Without that re-anchoring the
		// imported population could never be pruned (the eviction guard would be silently disabled by
		// the migration), and every pre-existing job would fail its committee draw, so it would get
		// neither audit nor payment. After an export and import, the original has them empty where the
		// re-imported chain carries the height.
		//
		// This list and the coverage table in `genesis_coverage_test.go` describe the same set, the
		// collections classified as re-anchored. They live in two packages, so neither can be derived
		// from the other. The coupling is safe in this direction: adding a re-anchored collection
		// without touching this list turns this test red, and forgetting to classify it turns the
		// other one red. Never widen this list to silence an unexplained difference; an unmotivated
		// exception makes this test decorative.
		jobstypes.StoreKey: {
			jobstypes.MinerRegisteredHeightKey.Bytes(),
			jobstypes.JobPoolFreezeHeightKey.Bytes(),
			// Epoch 15: the third re-anchored collection, the judge declaration height, re-dated
			// at the import anchor for the reason the coverage table gives.
			jobstypes.MinerJudgeDeclaredHeightKey.Bytes(),
			// Epoch 16: the stake low-water marks, set again at the import anchor on the stake each miner
			// holds (classified re-anchored in the coverage table).
			jobstypes.StakeLowKey.Bytes(),
			// Epoch 16: the unbonding queue, whose entries the import re-dates at its anchor. It holds coins,
			// so it is not left out: compareUnbondingQueue below checks every entry, field by field, before
			// this prefix is excepted from the byte comparison.
			jobstypes.UnbondingQueueKey.Bytes(),
		},

		// There is no `x/emission` exception, on purpose: the divergence is prevented at the source.
		//
		// Without a genesis write, `workpool` / `availpool` / `securitypool` are absent at export on a
		// chain where no epoch has released a tranche, and the import sets them to zero. Excepting them
		// would hide a real divergence of the emission pools, and those three pockets carry money.
		//
		// `InitGenesis` therefore writes the three pockets at zero on bootstrap
		// (`x/emission/keeper/genesis.go`), which makes their presence uniform and the round trip an
		// identity in both directions, including for a pocket that has really been emptied. An exception
		// that can be deleted must not be renewed.
	}

	compareUnbondingQueue(t, bApp, ctxA, newApp, ctxB)

	storeKeys := bApp.GetStoreKeys()
	require.NotEmpty(t, storeKeys)

	for _, appKeyA := range storeKeys {
		// only compare kvstores
		if _, ok := appKeyA.(*storetypes.KVStoreKey); !ok {
			continue
		}

		keyName := appKeyA.Name()
		appKeyB := newApp.GetKey(keyName)

		storeA := ctxA.KVStore(appKeyA)
		storeB := ctxB.KVStore(appKeyB)

		failedKVAs, failedKVBs := simtestutil.DiffKVStores(storeA, storeB, skipPrefixes[keyName])
		require.Equal(t, len(failedKVAs), len(failedKVBs), "unequal sets of key-values to compare %s, key stores %s and %s", keyName, appKeyA, appKeyB)

		t.Logf("compared %d different key/value pairs between %s and %s\n", len(failedKVAs), appKeyA, appKeyB)

		require.Equal(t, 0, len(failedKVAs), simtestutil.GetSimulationLog(keyName, bApp.SimulationManager().StoreDecoders, failedKVAs, failedKVBs))
	}
}

// compareUnbondingQueue checks the unbonding queue across an export and an import: the same entries, under the
// same sequences, with the same miner, amount, completion time and recipient. Only the creation height may change,
// and it changes to one value, the import anchor (x/jobs/keeper/genesis.go::InitGenesis), so that a withdrawal stays
// liable for every fault an imported job can still bring.
func compareUnbondingQueue(t *testing.T, a *App, ctxA sdk.Context, b *App, ctxB sdk.Context) {
	t.Helper()
	read := func(app *App, ctx sdk.Context) map[uint64]jobstypes.UnbondingEntry {
		out := map[uint64]jobstypes.UnbondingEntry{}
		require.NoError(t, app.JobsKeeper.UnbondingQueue.Walk(ctx, nil, func(seq uint64, e jobstypes.UnbondingEntry) (bool, error) {
			out[seq] = e
			return false, nil
		}))
		return out
	}
	qa, qb := read(a, ctxA), read(b, ctxB)
	require.Equal(t, len(qa), len(qb), "the unbonding queue gained or lost an entry at import")
	anchor := int64(-1)
	for seq, ea := range qa {
		eb, ok := qb[seq]
		require.True(t, ok, "unbonding entry %d is missing after import", seq)
		if anchor < 0 {
			anchor = eb.CreationHeight
		}
		require.Equal(t, anchor, eb.CreationHeight, "unbonding entry %d is not re-dated at the one import anchor", seq)
		ea.CreationHeight, eb.CreationHeight = 0, 0
		require.Equal(t, ea, eb, "unbonding entry %d changed at import", seq)
	}
	t.Logf("unbonding queue: %d entries compared across the export and the import", len(qa))
}

func TestAppSimulationAfterImport(t *testing.T) {
	config := simcli.NewConfigFromFlags()
	config.ChainID = SimAppChainID

	db, dir, logger, skip, err := simtestutil.SetupSimulation(config, "leveldb-app-sim", "Simulation", simcli.FlagVerboseValue, simcli.FlagEnabledValue)
	if skip {
		t.Skip("skipping application simulation after import")
	}
	require.NoError(t, err, "simulation setup failed")

	defer func() {
		require.NoError(t, db.Close())
		require.NoError(t, os.RemoveAll(dir))
	}()

	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = DefaultNodeHome

	bApp := New(logger, db, true, appOptions, fauxMerkleModeOpt, baseapp.SetChainID(SimAppChainID))
	require.Equal(t, Name, bApp.Name())

	// Run randomized simulation
	stopEarly, simParams, simErr := simulation.SimulateFromSeed(
		t,
		os.Stdout,
		bApp.BaseApp,
		simAppStateFn(bApp),
		simulationtypes.RandomAccounts,
		simtestutil.BuildSimulationOperations(bApp, bApp.AppCodec(), config, bApp.TxConfig()),
		BlockedAddresses(),
		config,
		bApp.AppCodec(),
	)

	// export state and simParams before the simulation error is checked
	err = simtestutil.CheckExportSimulation(bApp, config, simParams)
	require.NoError(t, err)
	require.NoError(t, simErr)

	if config.Commit {
		simtestutil.PrintStats(db)
	}

	if stopEarly {
		fmt.Println("can't export or import a zero-validator genesis, exiting test...")
		return
	}

	fmt.Printf("exporting genesis...\n")

	exported, err := bApp.ExportAppStateAndValidators(true, []string{}, []string{})
	require.NoError(t, err)

	fmt.Printf("importing genesis...\n")

	newDB, newDir, _, _, err := simtestutil.SetupSimulation(config, "leveldb-app-sim-2", "Simulation-2", simcli.FlagVerboseValue, simcli.FlagEnabledValue)
	require.NoError(t, err, "simulation setup failed")

	defer func() {
		require.NoError(t, newDB.Close())
		require.NoError(t, os.RemoveAll(newDir))
	}()

	newApp := New(log.NewNopLogger(), newDB, true, appOptions, fauxMerkleModeOpt, baseapp.SetChainID(SimAppChainID))
	require.Equal(t, Name, newApp.Name())

	_, err = newApp.InitChain(&abci.RequestInitChain{
		AppStateBytes: exported.AppState,
		ChainId:       SimAppChainID,
	})
	require.NoError(t, err)

	_, _, err = simulation.SimulateFromSeed(
		t,
		os.Stdout,
		newApp.BaseApp,
		simAppStateFn(bApp),
		simulationtypes.RandomAccounts,
		simtestutil.BuildSimulationOperations(newApp, newApp.AppCodec(), config, newApp.TxConfig()),
		BlockedAddresses(),
		config,
		bApp.AppCodec(),
	)
	require.NoError(t, err)
}

func TestAppStateDeterminism(t *testing.T) {
	if !simcli.FlagEnabledValue {
		t.Skip("skipping application simulation")
	}

	config := simcli.NewConfigFromFlags()
	config.InitialBlockHeight = 1
	config.ExportParamsPath = ""
	config.Commit = true
	config.ChainID = SimAppChainID

	seeds := []int64{1, 42, 4242}
	if config.Seed != simcli.DefaultSeedValue {
		seeds = []int64{config.Seed}
	}
	numSeeds := len(seeds)
	numTimesToRunPerSeed := 3
	appHashList := make([]json.RawMessage, numTimesToRunPerSeed)

	appOptions := viper.New()
	if FlagEnableStreamingValue {
		m := make(map[string]interface{})
		m["streaming.abci.keys"] = []string{"*"}
		m["streaming.abci.plugin"] = "abci_v1"
		m["streaming.abci.stop-node-on-err"] = true
		for key, value := range m {
			appOptions.SetDefault(key, value)
		}
	}
	appOptions.SetDefault(flags.FlagHome, t.TempDir())
	if simcli.FlagVerboseValue {
		appOptions.SetDefault(flags.FlagLogLevel, "debug")
	}

	for i, seed := range seeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			config.Seed = seed
			fmt.Println("config.Seed: ", config.Seed)

			for j := 0; j < numTimesToRunPerSeed; j++ {
				var logger log.Logger
				if simcli.FlagVerboseValue {
					logger = log.NewTestLogger(t)
				} else {
					logger = log.NewNopLogger()
				}

				db := dbm.NewMemDB()
				bApp := New(
					logger,
					db,
					true,
					appOptions,
					interBlockCacheOpt(),
					baseapp.SetChainID(SimAppChainID),
				)

				t.Cleanup(func() { require.NoError(t, db.Close()) })
				checks := &simulationChecks{t: t, app: bApp, maxSurplus: sdkmath.ZeroInt()}

				fmt.Printf(
					"running non-determinism simulation; seed %d: %d/%d, attempt: %d/%d\n",
					config.Seed, i+1, numSeeds, j+1, numTimesToRunPerSeed,
				)

				_, _, err := simulation.SimulateFromSeed(
					t,
					os.Stdout,
					bApp.BaseApp,
					simAppStateFn(bApp),
					simulationtypes.RandomAccounts,
					checks.weighted(simtestutil.BuildSimulationOperations(bApp, bApp.AppCodec(), config, bApp.TxConfig())),
					BlockedAddresses(),
					config,
					bApp.AppCodec(),
				)
				require.NoError(t, err)
				require.Positive(t, checks.operations, "the invariant checks must run after operations")
				checks.check(bApp.NewContextLegacy(true, cmtproto.Header{Height: bApp.LastBlockHeight()}))
				t.Logf("seed=%d attempt=%d checked_operations=%d max_jobs_surplus=%s", config.Seed, j+1, checks.operations, checks.maxSurplus)

				if config.Commit {
					simtestutil.PrintStats(db)
				}

				appHash := bApp.LastCommitID().Hash
				require.NotEmpty(t, appHash, "determinism must compare committed state")
				appHashList[j] = appHash

				if j != 0 {
					require.Equal(
						t, string(appHashList[0]), string(appHashList[j]),
						"non-determinism in seed %d: %d/%d, attempt: %d/%d\n", config.Seed, i+1, numSeeds, j+1, numTimesToRunPerSeed,
					)
				}
			}
		})
	}
}
