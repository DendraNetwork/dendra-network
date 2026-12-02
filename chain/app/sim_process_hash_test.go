package app

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	simulationtypes "github.com/cosmos/cosmos-sdk/types/simulation"
	"github.com/cosmos/cosmos-sdk/x/simulation"
	simcli "github.com/cosmos/cosmos-sdk/x/simulation/client/cli"
	"github.com/stretchr/testify/require"
)

// simPinnedGenesisTime is the default of the simulator's -GenesisTime flag in this package (2026-11-01T00:00:00Z).
// The SDK registers the flag with time.Now().Unix() as its default (x/simulation/client/cli/flags.go), and the
// simulated genesis of authz, staking, evidence, gov and epochs depends on it: two processes of the same tree, started
// in two different seconds, gave two different app hashes. A run that wants another start passes -GenesisTime.
const simPinnedGenesisTime int64 = 1793491200

// simChildEnv marks the process that TestSimulationHashChild runs in: the parent test starts the test binary twice
// with it set, so that each run is a process of its own with its own clock.
const simChildEnv = "DENDRA_SIM_HASH_CHILD"

var simHashLine = regexp.MustCompile(`(?m)^simhash genesis=(\d+) seed=(\d+) height=(\d+) operations=(\d+) hash=([0-9A-F]{64})$`)

// TestSimulationHashChild is not a test of its own: it plays one simulation to the end on real iavl stores and
// prints the committed app hash. It skips unless TestSimulationHashIsProcessIndependent started it.
func TestSimulationHashChild(t *testing.T) {
	if os.Getenv(simChildEnv) == "" {
		t.Skip("only played as a child of TestSimulationHashIsProcessIndependent")
	}
	const seed = 1
	config := simcli.NewConfigFromFlags()
	config.InitialBlockHeight = 1
	config.ExportParamsPath = ""
	config.Commit = true
	config.ChainID = SimAppChainID
	config.Seed = seed
	config.NumBlocks = 20
	config.BlockSize = 30

	appOptions := simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}
	db := dbm.NewMemDB()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	bApp := New(log.NewNopLogger(), db, true, appOptions, interBlockCacheOpt(), baseapp.SetChainID(SimAppChainID))
	checks := &simulationChecks{t: t, app: bApp, maxSurplus: sdkmath.ZeroInt()}

	_, _, err := simulation.SimulateFromSeed(
		t, os.Stdout, bApp.BaseApp, simAppStateFn(bApp), simulationtypes.RandomAccounts,
		checks.weighted(simtestutil.BuildSimulationOperations(bApp, bApp.AppCodec(), config, bApp.TxConfig())),
		BlockedAddresses(), config, bApp.AppCodec(),
	)
	require.NoError(t, err)
	require.Positive(t, checks.operations, "the simulation must execute operations")
	checks.check(bApp.NewContextLegacy(true, cmtproto.Header{Height: bApp.LastBlockHeight()}))
	hash := bApp.LastCommitID().Hash
	require.Len(t, hash, 32, "the bench must compare a committed state")
	fmt.Printf("simhash genesis=%d seed=%d height=%d operations=%d hash=%X\n",
		config.GenesisTime, seed, bApp.LastBlockHeight(), checks.operations, hash)
}

// simulateInChild plays TestSimulationHashChild in a new process of this test binary and returns the one simhash line.
func simulateInChild(t *testing.T, extra ...string) []string {
	t.Helper()
	self, err := os.Executable()
	require.NoError(t, err)
	args := append([]string{"-test.run=^TestSimulationHashChild$", "-test.count=1", "-test.v"}, extra...)
	cmd := exec.Command(self, args...) // #nosec G204 -- the test binary itself, fixed arguments
	cmd.Env = append(os.Environ(), simChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "child simulation failed:\n%s", out)
	m := simHashLine.FindAllStringSubmatch(string(out), -1)
	require.Len(t, m, 1, "the child must print exactly one simhash line, never none (a test that skipped is not a measurement):\n%s", out)
	return m[0]
}

// TestSimulationHashIsProcessIndependent: two processes of the same tree give the same committed app hash after the
// same simulation, whatever the second of their start. Before simPinnedGenesisTime, the second differed between the
// two runs and so did the hash (G114).
func TestSimulationHashIsProcessIndependent(t *testing.T) {
	if os.Getenv(simChildEnv) != "" {
		t.Skip("the child plays TestSimulationHashChild only")
	}
	var extra []string
	explicit := false
	flag.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "GenesisTime" })
	if explicit {
		extra = append(extra, fmt.Sprintf("-GenesisTime=%d", simcli.FlagGenesisTimeValue))
	} else {
		require.Equal(t, simPinnedGenesisTime, simcli.NewConfigFromFlags().GenesisTime,
			"the simulator must not default to the clock: see simPinnedGenesisTime")
	}

	first := simulateInChild(t, extra...)
	// Cross a second boundary: a clock-dependent genesis cannot match a run that started in the same second.
	time.Sleep(1100 * time.Millisecond)
	second := simulateInChild(t, extra...)

	require.Equal(t, first[1], second[1], "both processes must start from the same genesis time")
	require.Equal(t, first[5], second[5], "same tree, same seed, same genesis time: the app hash must be identical")
	t.Logf("two processes, genesis=%s height=%s operations=%s hash=%s", first[1], first[3], first[4], first[5])
}
