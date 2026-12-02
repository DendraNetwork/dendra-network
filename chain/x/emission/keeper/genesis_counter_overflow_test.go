package keeper_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// Counters whose sum does not fit in uint64.
//
// `reserveIsBacked` adds Reserve, WorkPool, AvailPool and JudgeFees in a wide integer, so the sum itself
// cannot wrap. Each counter is a uint64 the genesis file sets freely, so their sum can pass 2^64, and
// no udndr balance of a real chain comes near that: the genesis is unbacked and must be refused with
// the same message as any other shortfall. Converting the sum back to uint64 for the message panics
// instead, and InitChain dies on a "Uint64() out of bounds" that names neither the counters nor the
// way past.

// overflowSum is MaxUint64 + 1, the declared sum of the genesis below, written out in full because the
// message must print it exactly, not wrapped to 0.
const overflowSum = "18446744073709551616"

func overflowingGenesis() *types.GenesisState {
	g := types.DefaultGenesis()
	g.State = &types.EmissionState{Reserve: math.MaxUint64, WorkPool: 1}
	return g
}

// The refusal holds past uint64: an error that says what is wrong, never a panic.
func TestGenesisRefusesCountersPastUint64(t *testing.T) {
	f := initFixture(t) // backs GenesisReserveU, far below the declared sum

	var err error
	require.NotPanics(t, func() { err = f.keeper.InitGenesis(f.ctx, *overflowingGenesis()) },
		"counters summing past 2^64 must be refused by the message, not by a panic at InitChain")
	require.Error(t, err)
	require.Contains(t, err.Error(), "not backed")
	require.Contains(t, err.Error(), overflowSum, "the message prints the declared sum in full, not wrapped")
	require.Contains(t, err.Error(), "DENDRA_ALLOW_UNBACKED_RESERVE")

	_, rErr := f.keeper.Reserve.Get(f.ctx)
	require.Error(t, rErr, "nothing may be written when the genesis is refused")
}

// With the escape hatch open the overflowing genesis is treated like any other shortfall: a logged
// warning, and the state installed as carried, never a panic.
func TestGenesisEscapeHatchOnCountersPastUint64(t *testing.T) {
	t.Setenv("DENDRA_ALLOW_UNBACKED_RESERVE", "1")
	f := initFixture(t)

	var err error
	require.NotPanics(t, func() { err = f.keeper.InitGenesis(f.ctx, *overflowingGenesis()) },
		"the escape hatch must downgrade the refusal to a warning, not reach a panic")
	require.NoError(t, err, "with the hatch open an unbacked genesis loads, past uint64 as below it")

	r, rErr := f.keeper.Reserve.Get(f.ctx)
	require.NoError(t, rErr)
	require.Equal(t, uint64(math.MaxUint64), r, "the carried Reserve is installed as is")
	w, wErr := f.keeper.WorkPool.Get(f.ctx)
	require.NoError(t, wErr)
	require.Equal(t, uint64(1), w, "the carried WorkPool is installed as is")
}

// The judges' fees are part of the sum, so the refusal names them: an operator who reads three
// counters that add up to less than the printed total looks for the fourth in the wrong place.
func TestGenesisRefusalNamesJudgeFees(t *testing.T) {
	f := initFixture(t)
	f.bank.spendable = keeper.GenesisReserveU // the Reserve alone is backed
	g := types.DefaultGenesis()
	g.State = &types.EmissionState{Reserve: keeper.GenesisReserveU, JudgeFees: 777, LastSupply: 1}

	err := f.keeper.InitGenesis(f.ctx, *g)
	require.Error(t, err, "judges' fees with no coins behind them are a shortfall like the pools")
	require.Contains(t, err.Error(), "not backed")
	require.Contains(t, err.Error(), "JudgeFees 777", "the refusal names every counter it summed")
}
