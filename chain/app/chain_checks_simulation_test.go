package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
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
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/simulation"
	simcli "github.com/cosmos/cosmos-sdk/x/simulation/client/cli"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobssimulation "github.com/DendraNetwork/dendra-network/chain/x/jobs/simulation"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

const simulationReserve = uint64(1_000_000_000)

// emissionChecksJudgeFees are judges' fees the simulation genesis holds (x/emission/keeper/judge_pay.go): the
// module account backs them beside the Reserve and the two pools, so the identity sees the judges' money.
const emissionChecksJudgeFees = uint64(4321)

func fundedChainChecksStateFn(app *App) simtypes.AppStateFn {
	return emissionChecksStateFn(app, func(_ map[string]json.RawMessage, emission *emissiontypes.GenesisState) {
		emission.Params.EpochBlocks = 2
	}, 0)
}

// emissionChecksStateFn is the simulation genesis with a funded emission module: the Reserve, a WorkPool and an
// AvailPool, the judges' fees, and surplus coins no counter promises, all credited to the module account. edit
// sets the emission params, and may edit the other modules' genesis in raw.
func emissionChecksStateFn(app *App, edit func(map[string]json.RawMessage, *emissiontypes.GenesisState), surplus uint64) simtypes.AppStateFn {
	cdc := app.AppCodec()
	return simtestutil.AppStateFnWithExtendedCb(cdc, app.SimulationManager(), app.DefaultGenesis(),
		func(raw map[string]json.RawMessage) {
			fundSimMinerBonds(cdc, raw)
			raiseSimUnbondingToTheRule(cdc, raw)
			var emission emissiontypes.GenesisState
			cdc.MustUnmarshalJSON(raw[emissiontypes.ModuleName], &emission)
			edit(raw, &emission)
			emission.State = &emissiontypes.EmissionState{Reserve: simulationReserve, WorkPool: 700, AvailPool: 300, JudgeFees: emissionChecksJudgeFees}
			raw[emissiontypes.ModuleName] = cdc.MustMarshalJSON(&emission)
			var bank banktypes.GenesisState
			cdc.MustUnmarshalJSON(raw[banktypes.ModuleName], &bank)
			address := authtypes.NewModuleAddress(emissiontypes.ModuleName).String()
			coins := sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(simulationReserve+1000+emissionChecksJudgeFees+surplus)))
			found := false
			for i := range bank.Balances {
				if bank.Balances[i].Address == address {
					bank.Balances[i].Coins = bank.Balances[i].Coins.Add(coins...)
					found = true
				}
			}
			if !found {
				bank.Balances = append(bank.Balances, banktypes.Balance{Address: address, Coins: coins})
			}
			if !bank.Supply.Empty() {
				bank.Supply = bank.Supply.Add(coins...)
			}
			raw[banktypes.ModuleName] = cdc.MustMarshalJSON(&bank)
			// The emission state carries the supply the first epoch measures demand against: the udndr
			// this genesis puts in circulation, read from its own balances.
			supply := math.ZeroInt()
			for _, b := range bank.Balances {
				supply = supply.Add(b.Coins.AmountOf("udndr"))
			}
			emission.State.LastSupply = supply.Uint64()
			raw[emissiontypes.ModuleName] = cdc.MustMarshalJSON(&emission)
		})
}

// checkSimulationEmission is the identity of x/emission/keeper/epoch.go::RunEpoch, presence.go::runPresenceEpoch
// and genesis.go::reserveIsBacked, with equality: balance == Reserve + WorkPool + AvailPool + JudgeFees.
func checkSimulationEmission(t *testing.T, ctx context.Context, app *App) {
	t.Helper()
	total := math.ZeroInt()
	for _, item := range []collections.Item[uint64]{app.EmissionKeeper.Reserve, app.EmissionKeeper.WorkPool, app.EmissionKeeper.AvailPool} {
		n, err := item.Get(ctx)
		require.NoError(t, err)
		total = total.Add(math.NewIntFromUint64(n))
	}
	// InitGenesis writes JudgeFees only when it holds fees (x/emission/keeper/genesis.go::InitGenesis); absent, it is
	// worth zero, the rule of x/emission/keeper/epoch.go::poolValue. Any other read error is red.
	judges, err := app.EmissionKeeper.JudgeFees.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		judges = 0
	} else {
		require.NoError(t, err)
	}
	total = total.Add(math.NewIntFromUint64(judges))
	balance := app.BankKeeper.GetBalance(ctx, authtypes.NewModuleAddress(emissiontypes.ModuleName), "udndr").Amount
	require.Equal(t, total.String(), balance.String(), "emission balance at simulated block end: Reserve + WorkPool + AvailPool + JudgeFees")
}

func TestChainChecksSimulation(t *testing.T) {
	for _, seed := range []int64{1, 42, 4242} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			config := simcli.NewConfigFromFlags()
			config.Seed = seed
			config.NumBlocks = 20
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
			_, _, err := simulation.SimulateFromSeed(t, io.Discard, app.BaseApp, fundedChainChecksStateFn(app), simtypes.RandomAccounts,
				checks.weighted(operations), BlockedAddresses(), config, app.AppCodec())
			require.NoError(t, err)
			blocks := app.LastBlockHeight()
			require.Equal(t, int64(config.NumBlocks), blocks, "simulation must execute its blocks")
			finalCtx := app.NewContextLegacy(true, cmtproto.Header{Height: blocks})
			checks.check(finalCtx)
			reserve, err := app.EmissionKeeper.Reserve.Get(finalCtx)
			require.NoError(t, err)
			require.Positive(t, reserve)
			require.Less(t, reserve, simulationReserve, "funded epochs must release coins")
			security, err := app.EmissionKeeper.SecurityDistributedTotal.Get(finalCtx)
			require.NoError(t, err)
			require.Positive(t, security, "the simulation must transfer real emission coins")
			judges, err := app.EmissionKeeper.JudgeFees.Get(finalCtx)
			require.NoError(t, err)
			require.Equal(t, emissionChecksJudgeFees, judges, "the reserve split model never pays the judges' fees")
			surplus, err := jobsSurplus(finalCtx, app.JobsKeeper, app.BankKeeper.GetBalance(finalCtx, authtypes.NewModuleAddress(jobstypes.ModuleName), "udndr").Amount)
			require.NoError(t, err)
			require.Positive(t, deletes, "simulation must deliver a delete transaction")
			t.Logf("seed=%d blocks=%d block_size=%d deletes=%d jobs_surplus=%s max_jobs_surplus=%s emission_reserve=%d security_distributed=%d", seed, blocks, config.BlockSize, deletes, surplus, checks.maxSurplus, reserve, security)
		})
	}
}
