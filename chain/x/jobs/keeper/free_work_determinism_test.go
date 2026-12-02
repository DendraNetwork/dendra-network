package keeper_test

import (
	"fmt"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The gas FreeWork consumes must not depend on Go's map order. One operator runs two miners, mF has used
// its quota and mH has not, and a single transaction carries a commit for each. FreeWork refuses it at
// the first miner it finds over quota; walking the miners in map order made the number of store reads,
// so the gas, vary from one call to the next, and the gas of a transaction is hashed into the block's
// results (cometbft abci/types::DeterministicExecTxResult): two validators could disagree on a block.
// Found by the consensus review of this chantier (docs/chantiers/frais-invariants/relecture-consensus.md).
func TestFreeWorkGasIndependentOfMapOrder(t *testing.T) {
	f, ctx, op, opBz := freeFixture(t)
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.FreeMsgsPerBlock = 100
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	require.NoError(t, gvSetMiner(f, f.ctx, "mH", types.Miner{MinerId: "mH", Operator: op, Creator: op, Stake: 1000}))
	// mF uses its quota of 2 at this height.
	ok, err := f.keeper.FreeWork(ctx, []sdk.Msg{commitOf(op, "mF"), commitOf(op, "mF")}, [][]byte{opBz}, true, 500)
	require.NoError(t, err)
	require.True(t, ok)
	seen := map[uint64]int{}
	for i := 0; i < 400; i++ {
		c, _ := ctx.CacheContext()
		c = c.WithGasMeter(storetypes.NewGasMeter(10_000_000))
		ok, err := f.keeper.FreeWork(c, []sdk.Msg{commitOf(op, "mF"), commitOf(op, "mH")}, [][]byte{opBz}, true, 500)
		require.NoError(t, err)
		require.False(t, ok, "mF is over its quota: the transaction is not exempt")
		seen[c.GasMeter().GasConsumed()]++
	}
	require.Len(t, seen, 1, "the gas FreeWork consumes must not depend on map order: %v", seen)
}

// chargeMeter records every gas charge, in order.
type chargeMeter struct {
	storetypes.GasMeter
	charges []uint64
}

func (m *chargeMeter) ConsumeGas(amount storetypes.Gas, desc string) {
	m.charges = append(m.charges, amount)
	m.GasMeter.ConsumeGas(amount, desc)
}

// Not only the total: the sequence of FreeWork's gas charges must not depend on map order. A transaction
// whose gas limit ends inside FreeWork panics out of gas and reports the first prefix sum above its limit,
// so a walk that reads every miner in map order and decides afterwards keeps the total and still lets two
// validators disagree. Miners with every kind of quota record: q2 over quota, q1 under, q3 counted at an
// older height, q4 and mF with none. Bench of the second consensus review
// (docs/chantiers/frais-invariants/relecture-consensus-2.md).
func TestFreeWorkGasChargesIndependentOfMapOrder(t *testing.T) {
	f, ctx, op, opBz := freeFixture(t)
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.FreeMsgsPerBlock, p.FreeMsgsPerMinerPerBlock = 100, 3
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	for _, id := range []string{"q1", "q2", "q3", "q4"} {
		require.NoError(t, gvSetMiner(f, f.ctx, id, types.Miner{MinerId: id, Operator: op, Creator: op, Stake: 1000}))
	}
	h := uint64(ctx.BlockHeight())
	require.NoError(t, f.keeper.FreeUse.Set(ctx, "q1", types.FreeUse{Height: h, Count: 1}))
	require.NoError(t, f.keeper.FreeUse.Set(ctx, "q2", types.FreeUse{Height: h, Count: 3}))
	require.NoError(t, f.keeper.FreeUse.Set(ctx, "q3", types.FreeUse{Height: h - 5, Count: 2}))
	msgs := []sdk.Msg{commitOf(op, "q4"), commitOf(op, "q2"), commitOf(op, "mF"), commitOf(op, "q1"), commitOf(op, "q3")}
	seen := map[string]int{}
	for i := 0; i < 400; i++ {
		c, _ := ctx.CacheContext()
		m := &chargeMeter{GasMeter: storetypes.NewInfiniteGasMeter()}
		ok, err := f.keeper.FreeWork(c.WithGasMeter(m), msgs, [][]byte{opBz}, true, 500)
		require.NoError(t, err)
		require.False(t, ok, "q2 is over its quota: the transaction is not exempt")
		seen[fmt.Sprint(m.charges)]++
	}
	require.Len(t, seen, 1, "the sequence of gas charges of FreeWork must not depend on map order: %d sequences", len(seen))
}
