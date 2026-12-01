package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/header"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	abci "github.com/cometbft/cometbft/abci/types"
	cryptoenc "github.com/cometbft/cometbft/crypto/encoding"
	cmtproto "github.com/cometbft/cometbft/proto/tendermint/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	simtypes "github.com/cosmos/cosmos-sdk/types/simulation"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	"github.com/cosmos/cosmos-sdk/x/simulation"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobssimulation "github.com/DendraNetwork/dendra-network/chain/x/jobs/simulation"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The x/jobs simulation on the mainnet parameters (G43, step 2).
//
// The jobs, model registry and emission states are those of the genesis the decided table builds
// (genesis_mainnet_decided_table_test.go::TestMainnetGenesisFromTheDecidedTable, through
// genesis_mainnet.go::BuildMainnetGenesis): verification_mode, the sealed verdicts and their phases, the
// rounds, the dispute window and bond, the seed source and the judges' pay are read there, never written
// here. The operations are x/jobs/simulation/pipeline.go; the checks below run after every one of them.

const (
	// jobsSimBlocks spans the open phase of the table (30 days, about 345 blocks at the 7500 s a simulated
	// block lasts on average, x/simulation/simulate.go) and the first blocks after it.
	jobsSimBlocks    = 420
	jobsSimBlockSize = 4
	jobsSimAccounts  = 100
	// jobsSimFunding is what every simulation account holds besides its random genesis balance, in udndr:
	// a thousand DNDR, enough for dozens of bonds and disputes.
	jobsSimFunding = uint64(1_000_000_000)
	// jobsSimSeedEnv replays one seed instead of the fixed list.
	jobsSimSeedEnv = "DENDRA_JOBS_SIM_SEED"
)

var jobsSimSeeds = []int64{1, 7, 42}

// jobsSimGenesis is what the simulation takes from the mainnet genesis.
type jobsSimGenesis struct {
	time time.Time
	// state holds the jobs, model registry and emission genesis, as the mainnet genesis writes them.
	state map[string]json.RawMessage
	// modules holds the balances of the jobs and emission module accounts in the mainnet genesis, which
	// back the states above.
	modules map[string]sdk.Coins
}

var jobsSimModules = []string{jobstypes.ModuleName, modelregistrytypes.ModuleName, emissiontypes.ModuleName}

// jobsSimMainnetGenesis builds the mainnet genesis from the decided table and reads it back. The table is
// DENDRA_MAINNET_TABLE when it is set, and otherwise its place in the repository, as for
// modelregistry_price_cap_test.go::TestModelPriceCapIsTheTableSupply: the public tree has no
// dendra/onchain-staging and there alone the test skips; a tree that holds the directory without the
// table is red.
func jobsSimMainnetGenesis(t *testing.T) jobsSimGenesis {
	t.Helper()
	table := os.Getenv("DENDRA_MAINNET_TABLE")
	if table == "" {
		staging := filepath.Join("..", "..", "dendra", "onchain-staging")
		if _, err := os.Stat(staging); errors.Is(err, fs.ErrNotExist) {
			t.Skipf("%s is not in this tree, which is then the public one: no mainnet table to simulate on", staging)
		}
		table = filepath.Join(staging, "mainnet-genesis-table.json")
	}
	table, err := filepath.Abs(table)
	require.NoError(t, err)
	_, err = os.Stat(table)
	require.NoError(t, err, "the mainnet genesis table")
	out := filepath.Join(t.TempDir(), "mainnet-genesis.json")
	t.Setenv("DENDRA_MAINNET_TABLE", table)
	t.Setenv("DENDRA_DECIDED_GENESIS_OUT", out)
	t.Setenv("DENDRA_DECIDED_LIST_OUT", "")
	require.True(t, t.Run("decided_genesis", TestMainnetGenesisFromTheDecidedTable), "the decided table must build the mainnet genesis")
	gen, err := genutiltypes.AppGenesisFromFile(out)
	require.NoError(t, err, "the mainnet genesis the decided table wrote")

	var appState map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(gen.AppState, &appState))
	g := jobsSimGenesis{time: gen.GenesisTime, state: map[string]json.RawMessage{}, modules: map[string]sdk.Coins{}}
	for _, m := range jobsSimModules {
		raw, ok := appState[m]
		require.Truef(t, ok, "the mainnet genesis has no %s state", m)
		g.state[m] = raw
	}
	// The bank state is read as JSON, the codec being the app's: the balances of the two module accounts.
	var bank struct {
		Balances []struct {
			Address string `json:"address"`
			Coins   []struct {
				Denom  string `json:"denom"`
				Amount string `json:"amount"`
			} `json:"coins"`
		} `json:"balances"`
	}
	require.NoError(t, json.Unmarshal(appState[banktypes.ModuleName], &bank))
	for _, m := range []string{jobstypes.ModuleName, emissiontypes.ModuleName} {
		address := authtypes.NewModuleAddress(m).String()
		for _, b := range bank.Balances {
			if b.Address != address {
				continue
			}
			for _, c := range b.Coins {
				n, ok := sdkmath.NewIntFromString(c.Amount)
				require.Truef(t, ok, "balance %q of %s", c.Amount, m)
				g.modules[address] = g.modules[address].Add(sdk.NewCoin(c.Denom, n))
			}
		}
	}
	require.False(t, g.time.IsZero(), "the mainnet genesis has a genesis time")
	return g
}

// jobsSimStateFn is the simulation genesis: the SDK's random state for the other modules, the mainnet
// jobs, model registry and emission states, the module balances that back them, and each simulation
// account funded with jobsSimFunding.
func jobsSimStateFn(app *App, g jobsSimGenesis, accounts *[]simtypes.Account) simtypes.AppStateFn {
	cdc := app.AppCodec()
	return simtestutil.AppStateFnWithExtendedCb(cdc, app.SimulationManager(), app.DefaultGenesis(),
		func(raw map[string]json.RawMessage) {
			for _, m := range jobsSimModules {
				raw[m] = g.state[m]
			}
			var bank banktypes.GenesisState
			cdc.MustUnmarshalJSON(raw[banktypes.ModuleName], &bank)
			funding := sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewIntFromUint64(jobsSimFunding)))
			index := map[string]int{}
			for i, b := range bank.Balances {
				index[b.Address] = i
			}
			credit := func(address string, coins sdk.Coins) {
				if i, ok := index[address]; ok {
					bank.Balances[i].Coins = bank.Balances[i].Coins.Add(coins...)
					return
				}
				index[address] = len(bank.Balances)
				bank.Balances = append(bank.Balances, banktypes.Balance{Address: address, Coins: coins})
			}
			for _, a := range *accounts {
				credit(a.Address.String(), funding)
			}
			modules := make([]string, 0, len(g.modules))
			for address := range g.modules {
				modules = append(modules, address)
			}
			sort.Strings(modules)
			for _, address := range modules {
				credit(address, g.modules[address])
			}
			supply := sdk.NewCoins()
			for _, b := range bank.Balances {
				supply = supply.Add(b.Coins...)
			}
			bank.Supply = supply
			raw[banktypes.ModuleName] = cdc.MustMarshalJSON(&bank)
			// The emission state measures its first epoch's demand against the supply this genesis puts
			// in circulation (x/emission/keeper/genesis.go), the mainnet's plus the simulation accounts'.
			var emission emissiontypes.GenesisState
			cdc.MustUnmarshalJSON(raw[emissiontypes.ModuleName], &emission)
			if emission.State != nil {
				emission.State.LastSupply = supply.AmountOf("udndr").Uint64()
			}
			raw[emissiontypes.ModuleName] = cdc.MustMarshalJSON(&emission)
			raiseSimUnbondingToTheRule(cdc, raw)
		})
}

// jobsSimWorkModels lists the work models of the registry genesis, in its order
// (x/modelregistry/types/model.go::IsWorkKind).
func jobsSimWorkModels(t *testing.T, app *App, g jobsSimGenesis) []string {
	t.Helper()
	var registry modelregistrytypes.GenesisState
	require.NoError(t, app.AppCodec().UnmarshalJSON(g.state[modelregistrytypes.ModuleName], &registry))
	var ids []string
	for _, m := range registry.Models {
		if modelregistrytypes.IsWorkKind(m.Kind) {
			ids = append(ids, m.Id)
		}
	}
	require.NotEmpty(t, ids, "the mainnet registry has no work model")
	return ids
}

// jobsSimChecks are the invariants the simulation checks after every operation and at its end.
type jobsSimChecks struct {
	t       *testing.T
	app     *App
	pipe    *jobssimulation.Pipeline
	checked int
	// The stake ledger: per miner, its stake plus its unbonding entries at the last check, the bonds the
	// pipeline had delivered then, the amount of each held entry already seen, and the slash records already
	// seen.
	value  map[string]sdkmath.Int
	bonded map[string]uint64
	held   map[uint64]uint64
	slash  map[string]int
}

func newJobsSimChecks(t *testing.T, app *App, pipe *jobssimulation.Pipeline) *jobsSimChecks {
	return &jobsSimChecks{
		t: t, app: app, pipe: pipe,
		value: map[string]sdkmath.Int{}, bonded: map[string]uint64{}, held: map[uint64]uint64{}, slash: map[string]int{},
	}
}

func (c *jobsSimChecks) wrap(op simtypes.Operation) simtypes.Operation {
	return func(r *rand.Rand, app *baseapp.BaseApp, ctx sdk.Context, accounts []simtypes.Account, chainID string) (simtypes.OperationMsg, []simtypes.FutureOperation, error) {
		msg, future, err := op(r, app, ctx, accounts, chainID)
		if err == nil {
			c.check(ctx)
		}
		for i := range future {
			future[i].Op = c.wrap(future[i].Op)
		}
		return msg, future, err
	}
}

func (c *jobsSimChecks) weighted(ops []simtypes.WeightedOperation) []simtypes.WeightedOperation {
	out := make([]simtypes.WeightedOperation, len(ops))
	for i, op := range ops {
		out[i] = simulation.NewWeightedOperation(op.Weight(), c.wrap(op.Op()))
	}
	return out
}

// check runs every invariant on the state ctx reads.
func (c *jobsSimChecks) check(ctx sdk.Context) {
	t := c.t
	t.Helper()
	c.checked++
	k := c.app.JobsKeeper
	params, err := k.Params.Get(ctx)
	require.NoError(t, err)
	at := fmt.Sprintf("height %d", ctx.BlockHeight())

	// The bank: no negative coin, and the supply is the sum of the balances.
	balances, supply := sdk.Coins{}, sdk.Coins{}
	c.app.BankKeeper.IterateAllBalances(ctx, func(_ sdk.AccAddress, coin sdk.Coin) bool {
		require.False(t, coin.IsNegative(), at)
		balances = balances.Add(coin)
		return false
	})
	c.app.BankKeeper.IterateTotalSupply(ctx, func(coin sdk.Coin) bool {
		supply = supply.Add(coin)
		return false
	})
	require.Equal(t, supply.String(), balances.String(), "%s: bank supply must equal the account balances", at)
	total := supply.AmountOf("udndr")

	// No amount wrapped below zero: a uint64 that went under zero reads above the whole supply.
	bound := func(what string, n uint64) {
		require.Truef(t, sdkmath.NewIntFromUint64(n).LTE(total), "%s: %s = %d exceeds the supply %s (wrapped below zero)", at, what, n, total)
	}
	value := map[string]sdkmath.Int{}
	require.NoError(t, k.Miner.Walk(ctx, nil, func(id string, m jobstypes.Miner) (bool, error) {
		bound("stake of "+id, m.Stake)
		value[id] = sdkmath.NewIntFromUint64(m.Stake)
		return false, nil
	}))
	newHeld := map[string]sdkmath.Int{}
	require.NoError(t, k.UnbondingQueue.Walk(ctx, nil, func(seq uint64, u jobstypes.UnbondingEntry) (bool, error) {
		bound("unbonding entry "+strconv.FormatUint(seq, 10), u.Amount)
		if v, ok := value[u.MinerId]; ok {
			value[u.MinerId] = v.Add(sdkmath.NewIntFromUint64(u.Amount))
		}
		// A held pay is booked as a new entry or joins the miner's newest held entry, which keeps its
		// sequence (keeper/held_pay.go::queueHeldPay): what an entry grew by since the last check is booked.
		if u.Held {
			if grown := u.Amount - min(u.Amount, c.held[u.Seq]); grown > 0 {
				if v, ok := newHeld[u.MinerId]; ok {
					newHeld[u.MinerId] = v.Add(sdkmath.NewIntFromUint64(grown))
				} else {
					newHeld[u.MinerId] = sdkmath.NewIntFromUint64(grown)
				}
			}
			c.held[u.Seq] = u.Amount
		}
		return false, nil
	}))
	for name, held := range map[string]func(func(string, uint64) (bool, error)) error{
		"held_fee":             func(f func(string, uint64) (bool, error)) error { return k.HeldFee.Walk(ctx, nil, f) },
		"held_burn":            func(f func(string, uint64) (bool, error)) error { return k.HeldBurn.Walk(ctx, nil, f) },
		"held_validator_share": func(f func(string, uint64) (bool, error)) error { return k.HeldValidatorShare.Walk(ctx, nil, f) },
		"held_team_share":      func(f func(string, uint64) (bool, error)) error { return k.HeldTeamShare.Walk(ctx, nil, f) },
		"held_treasury_share":  func(f func(string, uint64) (bool, error)) error { return k.HeldTreasuryShare.Walk(ctx, nil, f) },
	} {
		require.NoError(t, held(func(job string, n uint64) (bool, error) {
			bound(name+" of "+job, n)
			return false, nil
		}))
	}
	pools, err := k.Pools.Get(ctx)
	if err == nil {
		bound("pools.treasury", pools.Treasury)
		bound("pools.team", pools.Team)
		bound("pools.validators", pools.Validators)
		bound("pools.miner_locked", pools.MinerLocked)
	}

	// The jobs module holds exactly what it owes: escrows, bonds, retained shares, stakes, unbonding
	// entries and the stored pools (jobs_accounting_test.go::jobsSurplus). A coin it holds for nobody, or
	// a liability no coin backs, is red.
	jobsBalance := c.app.BankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(jobstypes.ModuleName), "udndr").Amount
	surplus, err := jobsSurplus(ctx, k, jobsBalance)
	require.NoError(t, err, at)
	require.Truef(t, surplus.IsZero(), "%s: the jobs module holds %s udndr nobody is owed", at, surplus)

	// The emission identity with the judges' fees (x/emission/keeper/judge_pay.go): the module account
	// holds the Reserve, the two pools and the judges' fees x/jobs sent it, nothing else.
	e := c.app.EmissionKeeper
	owed := sdkmath.ZeroInt()
	for _, get := range []func() (uint64, error){
		func() (uint64, error) { return e.Reserve.Get(ctx) },
		func() (uint64, error) { return e.WorkPool.Get(ctx) },
		func() (uint64, error) { return e.AvailPool.Get(ctx) },
		func() (uint64, error) { return e.JudgeFees.Get(ctx) },
	} {
		// An item no write has set yet reads zero, as x/emission/keeper/epoch.go::poolValue reads it.
		n, err := get()
		if errors.Is(err, collections.ErrNotFound) {
			n, err = 0, nil
		}
		require.NoError(t, err, at)
		owed = owed.Add(sdkmath.NewIntFromUint64(n))
	}
	emissionBalance := c.app.BankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(emissiontypes.ModuleName), "udndr").Amount
	require.Equal(t, owed.String(), emissionBalance.String(), "%s: emission balance == reserve + work pool + avail pool + judge fees", at)

	// The jobs: the judges' share the settlement retained, the bond of an open dispute, and the slash
	// records, which no path of verification_mode 1 cancels.
	newSlash := map[string]sdkmath.Int{}
	authority, err := c.app.AuthKeeper.AddressCodec().BytesToString(k.GetAuthority())
	require.NoError(t, err)
	require.NoError(t, k.Job.Walk(ctx, nil, func(id string, job jobstypes.Job) (bool, error) {
		// First, so that a conviction that leaves its job open reads as such and not as the open dispute
		// the state then claims.
		if len(job.SlashRecords) > 0 {
			require.Containsf(t, job.State, "resolved", "%s: %s carries slash records and is not resolved, so a dispute could still cancel them", at, id)
		}
		if share, err := k.HeldJudgeShare.Get(ctx, id); err == nil {
			// keeper/msg_server_settle_semantic.go::settleOptimistic, judge_share_bps of the fee.
			require.Equalf(t, job.Fee*params.JudgeShareBps/10000, share, "%s: judges' share retained on %s", at, id)
		}
		if strings.Contains(job.State, "disputed") && !strings.Contains(job.State, "resolved") {
			// A human dispute escrows dispute_bond (keeper/msg_server_dispute.go::DisputeVerdict); the
			// audit lottery disputes in the name of the authority, with no bond
			// (keeper/audit_sampling.go::runOptimisticAudit).
			want := params.DisputeBond
			if job.Disputer == authority {
				want = 0
			}
			require.Equalf(t, want, job.DisputeBond, "%s: bond of the dispute on %s by %s", at, id, job.Disputer)
		}
		seen := c.slash[id]
		require.GreaterOrEqualf(t, len(job.SlashRecords), seen, "%s: slash records of %s were cancelled", at, id)
		for _, rec := range job.SlashRecords[seen:] {
			n := sdkmath.NewIntFromUint64(rec.Amount).Add(sdkmath.NewIntFromUint64(rec.HeldPayForfeited))
			if v, ok := newSlash[rec.MinerId]; ok {
				newSlash[rec.MinerId] = v.Add(n)
			} else {
				newSlash[rec.MinerId] = n
			}
		}
		c.slash[id] = len(job.SlashRecords)
		return false, nil
	}))

	// The stake ledger: what a miner holds in the module (its stake and its unbonding entries) rises only
	// by a bond the pipeline delivered or a held pay booked for it, and falls by at least every slash
	// recorded against it. A restitution, which only a cancelled slash allows, raises it beyond: the
	// restitution equals the cancelled slash, and verification_mode 1 cancels none.
	for id, v := range value {
		allowed, ok := c.value[id]
		if !ok {
			allowed = sdkmath.ZeroInt()
		}
		allowed = allowed.Add(sdkmath.NewIntFromUint64(c.pipe.Bonded[id] - c.bonded[id]))
		if n, ok := newHeld[id]; ok {
			allowed = allowed.Add(n)
		}
		if n, ok := newSlash[id]; ok {
			allowed = allowed.Sub(n)
		}
		require.Truef(t, v.LTE(allowed), "%s: miner %s holds %s in the module, more than the %s its bonds, its held pay and its slashes allow", at, id, v, allowed)
		c.bonded[id] = c.pipe.Bonded[id]
	}
	c.value = value

	// The sealed rounds run at the lengths the parameters give (keeper/audit_round.go::openSealedRound).
	require.NoError(t, k.VerdictRounds.Walk(ctx, nil, func(key string, round jobstypes.VerdictRound) (bool, error) {
		require.Equalf(t, params.VerdictCommitBlocks, round.CommitBlocks, "%s: commit phase of %s", at, key)
		require.Equalf(t, params.VerdictRevealBlocks, round.RevealBlocks, "%s: reveal phase of %s", at, key)
		require.Equalf(t, int64(params.VerdictRevealBlocks), round.RevealEnd-round.CommitEnd, "%s: reveal window of %s", at, key)
		require.Equalf(t, params.AuditMaxRounds, round.MaxRounds, "%s: rounds of %s", at, key)
		require.Truef(t, round.Round >= 1 && round.Round <= round.MaxRounds, "%s: round %d of %s outside 1..%d", at, round.Round, key, round.MaxRounds)
		return false, nil
	}))

	// The judges' pay in weighted mode counts one seat per counted vote revealed in time
	// (keeper/judge_pay.go::noteJudgeSeat); no emission epoch takes them within the run.
	var units uint64
	require.NoError(t, k.JudgeSeatUnits.Walk(ctx, nil, func(_ string, n uint64) (bool, error) {
		units += n
		return false, nil
	}))
	if params.JudgePayMode == jobstypes.JudgePayMode_JUDGE_PAY_MODE_OFF {
		require.Zerof(t, units, "%s: judge seats counted with the pay off", at)
	} else {
		require.Equalf(t, c.pipe.CountedReveals, units, "%s: judge seats == counted reveals", at)
	}

	// An adjudication the chain accepted ran after dispute_window
	// (keeper/msg_server_adjudicate.go::AdjudicateDispute).
	for _, a := range c.pipe.Adjudications {
		require.GreaterOrEqualf(t, a.Height, a.DisputeHeight+int64(params.DisputeWindow), "%s: adjudication of %s inside the dispute window", at, a.JobId)
	}
}

// jobsSimOutcome is what one run leaves for the determinism comparison and the report.
type jobsSimOutcome struct {
	appHash []byte
	pipe    *jobssimulation.Pipeline
	checked int
	blocks  int64
	states  map[string]int
	// judgeFees is the judges' fees waiting in x/emission at the end, treasury the stored treasury of
	// x/jobs: both move only when a job reaches its finality or a conviction.
	judgeFees, treasury uint64
	took                time.Duration
}

func jobsSimRun(t *testing.T, g jobsSimGenesis, seed int64, blocks int) jobsSimOutcome {
	t.Helper()
	start := time.Now()
	db := dbm.NewMemDB()
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	app := New(log.NewNopLogger(), db, true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()}, interBlockCacheOpt(), baseapp.SetChainID(SimAppChainID))
	pipe := jobssimulation.NewPipeline(app.AuthKeeper, app.BankKeeper, app.JobsKeeper, app.ModelregistryKeeper, app.TxConfig(), seed, jobsSimWorkModels(t, app, g))
	checks := newJobsSimChecks(t, app, pipe)
	err := jobsSimDrive(app, g, seed, blocks, checks.weighted(pipe.WeightedOperations()))
	require.NoError(t, err, "seed=%d: replay with %s=%d", seed, jobsSimSeedEnv, seed)
	height := app.LastBlockHeight()
	require.Equal(t, int64(blocks), height, "the simulation must run its blocks")
	final := app.NewContextLegacy(true, cmtproto.Header{Height: height})
	checks.check(final)

	states := map[string]int{}
	require.NoError(t, app.JobsKeeper.Job.Walk(final, nil, func(_ string, job jobstypes.Job) (bool, error) {
		// A resolved job is counted by its resolution, the suffix the keeper wrote after "+resolved".
		switch i := strings.Index(job.State, "+resolved"); {
		case i >= 0:
			states[job.State[i+1:]]++
		case strings.Contains(job.State, "disputed"):
			states["under_jury"]++
		case strings.Contains(job.State, "paid"):
			if held, err := app.JobsKeeper.HeldFee.Has(final, job.JobId); err == nil && held {
				states["paid_held"]++
			} else {
				states["paid_released"]++
			}
		default:
			states["open"]++
		}
		if len(job.SlashRecords) > 0 {
			states["slashed"]++
		}
		return false, nil
	}))
	out := jobsSimOutcome{appHash: app.LastCommitID().Hash, pipe: pipe, checked: checks.checked, blocks: height, states: states}
	out.judgeFees, err = app.EmissionKeeper.JudgeFees.Get(final)
	require.NoError(t, err, "judges' fees")
	pools, err := app.JobsKeeper.Pools.Get(final)
	require.NoError(t, err, "pools")
	out.treasury = pools.Treasury
	out.took = time.Since(start)
	return out
}

// jobsSimDrive runs the simulation: the block loop of x/simulation/simulate.go::SimulateFromSeedX, in the
// same order within a block (FinalizeBlock, the operations queued for the height, jobsSimBlockSize
// weighted operations, then SimWriteState and Commit), with the same 5000 to 10000 s between blocks and
// the same context for the operations, but without the validator noise of the SDK's mock CometBFT: every
// validator signs every block and no double-sign evidence comes. With that noise, nothing in a run of
// x/jobs operations creates or unjails a validator, and for many seeds the evidence tombstones the whole
// set long before the end of the open phase (seed 1: every one of 100 validators by block 81).
func jobsSimDrive(app *App, g jobsSimGenesis, seed int64, blocks int, ops []simtypes.WeightedOperation) error {
	r := rand.New(rand.NewSource(seed))
	accounts := simtypes.RandomAccounts(r, jobsSimAccounts)
	config := simtypes.Config{
		Seed: seed, InitialBlockHeight: 1, GenesisTime: g.time.Unix(), NumBlocks: blocks, BlockSize: jobsSimBlockSize,
		ChainID: SimAppChainID, Commit: true,
	}
	appState, accounts, chainID, blockTime := jobsSimStateFn(app, g, &accounts)(r, accounts, config)
	blocked := BlockedAddresses()
	accs := accounts[:0:0]
	for _, a := range accounts {
		if !blocked[a.Address.String()] {
			accs = append(accs, a)
		}
	}
	started, err := app.InitChain(&abci.RequestInitChain{
		AppStateBytes: appState, ChainId: chainID, Time: blockTime, InitialHeight: 1,
		// x/simulation/params.go::randomConsensusParams, without its random block size.
		ConsensusParams: &cmtproto.ConsensusParams{
			Block:     &cmtproto.BlockParams{MaxBytes: 22020096, MaxGas: -1},
			Validator: &cmtproto.ValidatorParams{PubKeyTypes: []string{cmttypes.ABCIPubKeyTypeEd25519}},
			Evidence:  &cmtproto.EvidenceParams{MaxAgeNumBlocks: 302400, MaxAgeDuration: 504 * time.Hour, MaxBytes: 10000},
		},
	})
	if err != nil {
		return fmt.Errorf("init chain: %w", err)
	}
	// The validator set of the next block, updated one block late as x/simulation/mock_cometbft.go::
	// updateValidators does.
	validators, next := map[string]abci.ValidatorUpdate{}, map[string]abci.ValidatorUpdate{}
	update := func(set map[string]abci.ValidatorUpdate, updates []abci.ValidatorUpdate) {
		for _, u := range updates {
			key := fmt.Sprintf("%X", u.PubKey.GetEd25519())
			if u.Power == 0 {
				delete(set, key)
			} else {
				set[key] = u
			}
		}
	}
	update(validators, started.Validators)
	update(next, started.Validators)
	total := 0
	for _, op := range ops {
		total += op.Weight()
	}
	// x/simulation/operation.go::getSelectOpFn.
	selectOp := func() simtypes.Operation {
		x := r.Intn(total)
		for _, op := range ops {
			if x <= op.Weight() {
				return op.Op()
			}
			x -= op.Weight()
		}
		return ops[0].Op()
	}
	queue := map[int][]simtypes.Operation{}
	enqueue := func(future []simtypes.FutureOperation) error {
		for _, f := range future {
			if f.BlockHeight == 0 {
				return errors.New("a future operation without a height: the pipeline books by height only")
			}
			queue[f.BlockHeight] = append(queue[f.BlockHeight], f.Op)
		}
		return nil
	}
	for height := int64(1); height <= int64(blocks); height++ {
		keys := make([]string, 0, len(validators))
		for key := range validators {
			keys = append(keys, key)
		}
		if len(keys) == 0 {
			return fmt.Errorf("no validator left at block %d", height)
		}
		sort.Strings(keys)
		votes := make([]abci.VoteInfo, 0, len(keys))
		for _, key := range keys {
			pk, err := cryptoenc.PubKeyFromProto(validators[key].PubKey)
			if err != nil {
				return err
			}
			votes = append(votes, abci.VoteInfo{
				Validator: abci.Validator{Address: pk.Address(), Power: validators[key].Power}, BlockIdFlag: cmtproto.BlockIDFlagCommit,
			})
		}
		proposer := votes[r.Intn(len(votes))].Validator.Address
		res, err := app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: height, Time: blockTime, ProposerAddress: proposer, DecidedLastCommit: abci.CommitInfo{Votes: votes},
		})
		if err != nil {
			return fmt.Errorf("finalize block %d: %w", height, err)
		}
		ctx := app.NewContextLegacy(false, cmtproto.Header{Height: height, Time: blockTime, ProposerAddress: proposer, ChainID: chainID}).
			WithHeaderInfo(header.Info{Height: height, Time: blockTime, ChainID: chainID})
		// The queued operations of the height, then their own future operations: one booked for the
		// height itself never runs, as in x/simulation/simulate.go::runQueuedOperations.
		var booked []simtypes.FutureOperation
		for _, op := range queue[int(height)] {
			_, future, err := op(r, app.BaseApp, ctx, accs, chainID)
			if err != nil {
				return fmt.Errorf("block %d, queued operation: %w", height, err)
			}
			booked = append(booked, future...)
		}
		delete(queue, int(height))
		if err := enqueue(booked); err != nil {
			return err
		}
		for range jobsSimBlockSize {
			msg, future, err := selectOp()(r, app.BaseApp, ctx, accs, chainID)
			if err != nil {
				return fmt.Errorf("block %d, operation %s: %w", height, msg.Name, err)
			}
			if err := enqueue(future); err != nil {
				return err
			}
		}
		app.SimWriteState()
		if _, err := app.Commit(); err != nil {
			return fmt.Errorf("commit %d: %w", height, err)
		}
		blockTime = blockTime.Add(time.Duration(5000+r.Intn(5000)) * time.Second)
		validators = next
		next = map[string]abci.ValidatorUpdate{}
		for key, v := range validators {
			next[key] = v
		}
		update(next, res.ValidatorUpdates)
	}
	return nil
}

// TestJobsSimMainnet runs x/jobs/simulation/pipeline.go on the mainnet genesis for each fixed seed, twice,
// with the invariants of jobsSimChecks.check after every operation, and requires every operation to
// deliver (or, for finalize_job and settle_pay, to be refused for the reason mode 1 gives), a replacement
// round, an adjudication, stake moves of seated jurors, and the same app hash, block hashes and results
// digest from both runs of a seed. DENDRA_JOBS_SIM_SEED replays one seed.
//
// On the paths the pipeline reaches, the checks guard: the jobs module balance against what it owes
// (jobs_accounting_test.go::jobsSurplus, as x/jobs/keeper/antievasion.go::releaseHeld pays it out), the
// emission identity (x/jobs/keeper/judge_pay.go::payJudgeShare), the stake ledger and the slash records
// (x/jobs/keeper/slash_miner.go::slashMiner, x/jobs/keeper/msg_server_adjudicate.go::AdjudicateDispute),
// no stake wrapped below zero (x/jobs/keeper/msg_server_stake.go::UnbondStake), the round lengths
// (x/jobs/keeper/audit_round.go::openSealedRound), the judges' share
// (x/jobs/keeper/msg_server_settle_semantic.go::settleOptimistic), the dispute bond
// (x/jobs/keeper/msg_server_dispute.go::DisputeVerdict), the judge seats
// (x/jobs/keeper/judge_pay.go::noteJudgeSeat) and the dispute window (the refusal adjudicate expects).
func TestJobsSimMainnet(t *testing.T) {
	g := jobsSimMainnetGenesis(t)
	seeds := jobsSimSeeds
	if s := os.Getenv(jobsSimSeedEnv); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		require.NoErrorf(t, err, "%s=%q is not a seed", jobsSimSeedEnv, s)
		seeds = []int64{n}
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Logf("seed=%d replay: %s=%d go test ./app -run '^TestJobsSimMainnet$' -count=1 -v", seed, jobsSimSeedEnv, seed)
			first := jobsSimRun(t, g, seed, jobsSimBlocks)
			second := jobsSimRun(t, g, seed, jobsSimBlocks)
			require.NotEmpty(t, first.appHash, "determinism must compare committed state")
			require.Equalf(t, fmt.Sprintf("%X", first.appHash), fmt.Sprintf("%X", second.appHash), "seed=%d: app hash differs between two runs", seed)
			require.Equalf(t, len(first.pipe.AppHashes), len(second.pipe.AppHashes), "seed=%d: block count", seed)
			for i := range first.pipe.AppHashes {
				require.Truef(t, bytes.Equal(first.pipe.AppHashes[i], second.pipe.AppHashes[i]), "seed=%d: app hash of block %d differs", seed, i+1)
			}
			require.Equalf(t, fmt.Sprintf("%X", first.pipe.ResultsDigest()), fmt.Sprintf("%X", second.pipe.ResultsDigest()), "seed=%d: results digest differs", seed)

			p := first.pipe
			t.Logf("seed=%d blocks=%d checks=%d app_hash=%X results=%X took=%s+%s", seed, first.blocks, first.checked, first.appHash, p.ResultsDigest(), first.took.Round(time.Millisecond), second.took.Round(time.Millisecond))
			t.Logf("seed=%d seeds=%d outages=%d rounds=%d counted_reveals=%d seated_stake_moves=%d adjudications=%d in_window_attempts=%d jobs=%d judge_fees=%d treasury=%d states=%v",
				seed, p.Seeds, p.Outages, p.Rounds, p.CountedReveals, p.SeatedStakeMoves, len(p.Adjudications), p.InWindowAttempts, len(p.Jobs()), first.judgeFees, first.treasury, first.states)
			for _, line := range strings.Split(strings.TrimSpace(p.Tally.String()), "\n") {
				t.Logf("seed=%d %s", seed, line)
			}
			for _, op := range []string{
				jobssimulation.OpCreateMiner, jobssimulation.OpDeclareJudge, jobssimulation.OpOpenJob, jobssimulation.OpCommit,
				jobssimulation.OpSettleSemantic, jobssimulation.OpDispute, jobssimulation.OpSeal, jobssimulation.OpReveal,
				jobssimulation.OpAdjudicate, jobssimulation.OpAddStake, jobssimulation.OpUnbondStake,
			} {
				require.Positivef(t, p.Tally.Get(op).Delivered, "seed=%d: %s must deliver", seed, op)
			}
			for _, op := range []string{jobssimulation.OpFinalizeJob, jobssimulation.OpSettlePay} {
				require.Zerof(t, p.Tally.Get(op).Delivered, "seed=%d: %s cannot succeed in verification_mode 1", seed, op)
				require.Positivef(t, p.Tally.Get(op).RefusedTotal(), "seed=%d: %s must be tried", seed, op)
			}
			require.Positivef(t, p.Seeds, "seed=%d: the seam must plant seeds", seed)
			require.Positivef(t, p.Outages, "seed=%d: the seam must leave blocks without a seed", seed)
			require.Positivef(t, p.Rounds, "seed=%d: a replacement round must open", seed)
			require.Positivef(t, p.CountedReveals, "seed=%d: votes must count", seed)
			require.Positivef(t, p.SeatedStakeMoves, "seed=%d: a seated juror must move its stake", seed)
			require.Positivef(t, p.InWindowAttempts, "seed=%d: an adjudication must be tried inside the dispute window", seed)
			require.Positivef(t, first.states["slashed"], "seed=%d: a slash must be recorded", seed)
			require.Positivef(t, first.judgeFees, "seed=%d: the judges' share must reach x/emission", seed)
			require.Positivef(t, first.treasury, "seed=%d: the treasury must receive its cut or a slash", seed)
		})
	}
}
