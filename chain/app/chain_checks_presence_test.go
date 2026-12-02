package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	simtypes "github.com/cosmos/cosmos-sdk/types/simulation"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/simulation"
	simcli "github.com/cosmos/cosmos-sdk/x/simulation/client/cli"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobssimulation "github.com/DendraNetwork/dendra-network/chain/x/jobs/simulation"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// emissionChecksPresenceSurplus are coins the simulation genesis credits to the emission module beyond every
// counter, as the project pockets' staking rewards withdrawn there: the first presence epoch sweeps them into the
// Reserve (x/emission/keeper/presence.go::runPresenceEpoch).
const emissionChecksPresenceSurplus = uint64(98765)

// emissionChecksTable reads the entries of the mainnet genesis table
// (dendra/onchain-staging/mainnet-genesis-table.json): DENDRA_MAINNET_TABLE when it is set, and otherwise its place
// in the repository, as app/modelregistry_price_cap_test.go::TestModelPriceCapIsTheTableSupply reads it. The
// public tree has no dendra/onchain-staging, and there alone the test skips; a tree that holds the directory
// without the table, or a table that does not parse, is red.
func emissionChecksTable(t *testing.T) map[string]map[string]json.RawMessage {
	t.Helper()
	path := os.Getenv("DENDRA_MAINNET_TABLE")
	if path == "" {
		staging := filepath.Join("..", "..", "dendra", "onchain-staging")
		if _, err := os.Stat(staging); errors.Is(err, fs.ErrNotExist) {
			t.Skipf("%s is not in this tree, which is then the public one: no mainnet table to read", staging)
		}
		path = filepath.Join(staging, "mainnet-genesis-table.json")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "the mainnet genesis table")
	var tab struct {
		Entries map[string]map[string]json.RawMessage `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab), path)
	require.NotEmpty(t, tab.Entries, "%s has no entries", path)
	return tab.Entries
}

// emissionChecksMainnetEmission builds the mainnet genesis by app/genesis_mainnet.go::BuildMainnetGenesis over the
// builder fixture (genesis_mainnet_test.go::newMainnetFixture), with every decided emission.params entry of the
// mainnet table placed at its path (genesis_mainnet_decided_table_test.go::placeDecided), and returns the emission
// params the built genesis holds. The one entry the table leaves to decide, emission.params.project_addresses,
// keeps the fixture's four pockets, the rule its decide text gives; any other open entry is red. Every field of the
// presence params, the model and the epoch must have their entry in the table and hold its value in the genesis.
func emissionChecksMainnetEmission(t *testing.T, entries map[string]map[string]json.RawMessage) emissiontypes.Params {
	t.Helper()
	var paths []string
	for p := range entries {
		if strings.HasPrefix(p, "emission.params.") {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	f := newMainnetFixture(t)
	for _, p := range paths {
		e := entries[p]
		if _, open := e["decide"]; open {
			require.Equalf(t, "emission.params.project_addresses", p, "%s is still to decide in the table: write how the key ceremony fills it", p)
			continue
		}
		v, ok := e["value"]
		require.Truef(t, ok, "table entry %s holds neither a value nor a decide", p)
		f.placeDecided(t, p, v)
	}
	gen, err := f.build(t)
	require.NoError(t, err, "the emission params of the mainnet table do not build a mainnet genesis")
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gen.AppState, &state))
	cdc := f.app.AppCodec()
	var em emissiontypes.GenesisState
	require.NoError(t, cdc.UnmarshalJSON(state[emissiontypes.ModuleName], &em))
	require.Equal(t, emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE, em.Params.Model, "app/genesis_mainnet_pay.go::CheckMainnetPresencePay")
	require.NotNil(t, em.Params.Presence)

	// The codec writes every field, zeros included: each one is a key the table decides and the genesis holds.
	bz, err := cdc.MarshalJSON(em.Params.Presence)
	require.NoError(t, err)
	var built map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(bz, &built))
	bz, err = cdc.MarshalJSON(&emissiontypes.PresenceParams{})
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(bz, &fields))
	require.NotEmpty(t, fields)
	for k := range fields {
		e, ok := entries["emission.params.presence."+k]
		require.Truef(t, ok, "the table does not decide presence.%s, which would read as zero", k)
		require.JSONEqf(t, string(e["value"]), string(built[k]), "presence.%s: the built genesis does not hold the table's value", k)
	}
	bz, err = cdc.MarshalJSON(&em.Params)
	require.NoError(t, err)
	var top map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(bz, &top))
	for _, k := range []string{"model", "epoch_blocks"} {
		e, ok := entries["emission.params."+k]
		require.Truef(t, ok, "the table does not decide emission.params.%s", k)
		require.JSONEqf(t, string(e["value"]), string(top[k]), "emission.params.%s: the built genesis does not hold the table's value", k)
	}
	return em.Params
}

// emissionChecksTableUint is the decided value of one table entry, a string of digits as the binary writes an
// integer. An entry that is absent, still to decide, or not a whole number is red.
func emissionChecksTableUint(t *testing.T, entries map[string]map[string]json.RawMessage, path string) uint64 {
	t.Helper()
	e, ok := entries[path]
	require.Truef(t, ok, "the table has no entry %s", path)
	v, ok := e["value"]
	require.Truef(t, ok, "%s holds no value", path)
	var s string
	require.NoErrorf(t, json.Unmarshal(v, &s), "%s is written as a string of digits", path)
	n, err := strconv.ParseUint(s, 10, 64)
	require.NoErrorf(t, err, "%s %q", path, s)
	return n
}

// emissionChecksCounter reads a counter that is worth zero when it was never written (x/emission/keeper/epoch.go::poolValue).
func emissionChecksCounter(t *testing.T, ctx sdk.Context, item collections.Item[uint64]) uint64 {
	t.Helper()
	n, err := item.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0
	}
	require.NoError(t, err)
	return n
}

// TestEmissionChecksPresenceSimulation is app/chain_checks_simulation_test.go::TestChainChecksSimulation under the
// model the mainnet genesis must select (app/genesis_mainnet_pay.go::CheckMainnetPresencePay), with the model and
// the presence params of the mainnet genesis built from the table (emissionChecksMainnetEmission): every block
// runs x/emission/keeper/presence.go::runPresenceEpoch from BeginBlock, against the real x/staking, x/distribution,
// x/bank and the x/jobs presence and judge sources. The genesis funds every counter of the identity (Reserve,
// WorkPool, AvailPool, JudgeFees) and surplus coins none of them promises. The identity is checked after every
// operation (simulation_checks_test.go::check); at the end, the sweep took exactly the surplus and never the
// judges' fees, the Reserve accounts for every coin it paid, and every coin that left the module is a counted
// payment.
//
// The epoch is one block, where the mainnet's is the table's epoch_blocks: the first epoch then sweeps the surplus
// at the BeginBlock of block 1, before any transaction, and the identity holds with equality at every check. The
// presence rates are per epoch and the cap per year of epochs (PresenceParams.EpochsPerYear, from period_epochs and
// periods_per_year), so the length of an epoch in blocks changes none of them.
//
// x/jobs refuses at InitGenesis a genesis whose GPU presence has no availability cadence
// (x/jobs/keeper/genesis.go::InitGenesis, x/jobs/types::CheckPresenceCadence). Its mainnet cadence, the table's
// jobs.params.avail_epoch_blocks with the challenge prorata, fits no epoch of one block, so the simulation takes
// the table's avail_epoch_blocks with the prorata off: no challenge rolls within its blocks, and GPU presence pays
// nothing here, since no simulated miner works. GPU pay at the table's values runs in
// x/emission/keeper/chain_checks_presence_test.go::TestChainChecksEmissionPresenceSimulation.
func TestEmissionChecksPresenceSimulation(t *testing.T) {
	const numBlocks = 20
	entries := emissionChecksTable(t)
	mainnet := emissionChecksMainnetEmission(t, entries)
	availEpoch := emissionChecksTableUint(t, entries, "jobs.params.avail_epoch_blocks")
	require.Greater(t, availEpoch, uint64(numBlocks), "premise: no availability challenge rolls within the simulated blocks")
	for _, seed := range []int64{1, 42, 4242} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			config := simcli.NewConfigFromFlags()
			config.Seed = seed
			config.NumBlocks = numBlocks
			config.BlockSize = 5
			config.Commit = true
			config.ChainID = SimAppChainID
			db := dbm.NewMemDB()
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			options := simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}
			app := New(log.NewNopLogger(), db, true, options, fauxMerkleModeOpt, baseapp.SetChainID(SimAppChainID))
			deletes := 0
			create := jobssimulation.SimulateMsgCreateMiner(app.AuthKeeper, app.BankKeeper, app.JobsKeeper, app.TxConfig())
			deleteMiner := jobssimulation.SimulateMsgDeleteMiner(app.AuthKeeper, app.BankKeeper, app.JobsKeeper, app.TxConfig())
			checks := &simulationChecks{t: t, app: app, maxSurplus: math.ZeroInt()}
			checkedDelete := func(r *rand.Rand, base *baseapp.BaseApp, ctx sdk.Context, accounts []simtypes.Account, chainID string) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
				checks.check(ctx)
				msg, future, err := deleteMiner(r, base, ctx, accounts, chainID)
				require.Equal(t, sdk.MsgTypeURL(&jobstypes.MsgDeleteMiner{}), msg.Name)
				if err == nil && msg.OK {
					deletes++
				}
				return msg, future, err
			}
			operations := []simtypes.WeightedOperation{simulation.NewWeightedOperation(100, create), simulation.NewWeightedOperation(100, checkedDelete)}
			cdc := app.AppCodec()
			stateFn := emissionChecksStateFn(app, func(raw map[string]json.RawMessage, emission *emissiontypes.GenesisState) {
				presence := *mainnet.Presence
				emission.Params.Model = mainnet.Model
				emission.Params.Presence = &presence
				emission.Params.EpochBlocks = 1
				require.NoError(t, emission.Params.Validate())
				var jobs jobstypes.GenesisState
				cdc.MustUnmarshalJSON(raw[jobstypes.ModuleName], &jobs)
				jobs.Params.AvailEpochBlocks = availEpoch
				jobs.Params.PresenceProrata = nil
				require.NoError(t, jobs.Params.Validate())
				require.NoError(t, jobstypes.CheckPresenceCadence(jobs.Params, emission.Params.EpochBlocks, emission.Params.GPUPresencePaid()))
				raw[jobstypes.ModuleName] = cdc.MustMarshalJSON(&jobs)
			}, emissionChecksPresenceSurplus)
			_, _, err := simulation.SimulateFromSeed(t, io.Discard, app.BaseApp, stateFn, simtypes.RandomAccounts,
				checks.weighted(operations), BlockedAddresses(), config, app.AppCodec())
			require.NoError(t, err)
			blocks := app.LastBlockHeight()
			require.Equal(t, int64(config.NumBlocks), blocks, "simulation must execute its blocks")
			ctx := app.NewContextLegacy(true, cmtproto.Header{Height: blocks})
			checks.check(ctx)

			ek := app.EmissionKeeper
			params, err := ek.Params.Get(ctx)
			require.NoError(t, err)
			require.Equal(t, emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE, params.Model)
			require.Equal(t, uint64(blocks), emissionChecksCounter(t, ctx, ek.LastEpoch), "an epoch at every block")
			st, err := ek.Presence.Get(ctx)
			require.NoError(t, err, "the presence epochs write their state")
			require.Equal(t, emissionChecksPresenceSurplus, st.SweptTotal, "the sweep takes the surplus, and never the judges' fees")
			require.Positive(t, st.DelegatorPaidTotal, "the presence model must pay real coins")
			require.Equal(t, uint64(700), emissionChecksCounter(t, ctx, ek.WorkPool), "the presence model pays no pool")
			require.Equal(t, uint64(300), emissionChecksCounter(t, ctx, ek.AvailPool), "the presence model pays no pool")

			judges := emissionChecksCounter(t, ctx, ek.JudgeFees)
			judgePaid := emissionChecksCounter(t, ctx, ek.JudgePaidTotal)
			unwound := emissionChecksCounter(t, ctx, ek.UnwoundPaidTotal)
			require.LessOrEqual(t, judges, emissionChecksJudgeFees, "no judges' fee arrives in this simulation")
			fromFees := emissionChecksJudgeFees - judges
			require.LessOrEqual(t, fromFees, judgePaid, "the judges' fees leave only to pay the judges")
			fromReserve := judgePaid - fromFees
			reserve := emissionChecksCounter(t, ctx, ek.Reserve)
			require.Equal(t, simulationReserve+st.SweptTotal-st.GpuPaidTotal-st.DelegatorPaidTotal-fromReserve-unwound, reserve,
				"the Reserve loses what it paid and gains what was swept")
			funded := simulationReserve + 1000 + emissionChecksJudgeFees + emissionChecksPresenceSurplus
			balance := app.BankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(emissiontypes.ModuleName), "udndr").Amount
			require.Equal(t, math.NewIntFromUint64(funded-st.GpuPaidTotal-st.DelegatorPaidTotal-judgePaid-unwound).String(), balance.String(),
				"every coin that left the module is a counted payment")
			require.Positive(t, deletes, "simulation must deliver a delete transaction")
			t.Logf("seed=%d blocks=%d epochs=%d gpu_paid=%d delegator_paid=%d judge_paid=%d unwound_paid=%d swept=%d reserve=%d judge_fees=%d factor_ppm=%d",
				seed, blocks, blocks, st.GpuPaidTotal, st.DelegatorPaidTotal, judgePaid, unwound, st.SweptTotal, reserve, judges, st.FactorPpm)
		})
	}
}
