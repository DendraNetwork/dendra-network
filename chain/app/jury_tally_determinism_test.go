package app

import (
	"bytes"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/core/header"
	abci "github.com/cometbft/cometbft/abci/types"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// A dispute adjudication uses the same gas on every node. MsgAdjudicateDispute needs no permission, and
// x/jobs/keeper/antievasion.go::juryTally reads every anchored seat of the audit jury; each read charges
// gas by the size of the miner record. A transaction whose gas limit ends inside the handler panics out
// of gas and reports the first partial sum above its limit as its GasUsed, which LastResultsHash hashes:
// the sequence of charges, not only their total, must not depend on Go's map order. Found by the second
// consensus review of this chantier (docs/chantiers/frais-invariants/relecture-consensus-2.md, its bench
// TestR3AdjudicateGasUsedSameOnEveryNode, taken up here).

// traceMeter records every gas charge, in order.
type traceMeter struct {
	storetypes.GasMeter
	charges []uint64
}

func (m *traceMeter) ConsumeGas(amount storetypes.Gas, desc string) {
	m.charges = append(m.charges, amount)
	m.GasMeter.ConsumeGas(amount, desc)
}

// crossing is the GasConsumed a meter of limit l reports after its out-of-gas panic, fed these charges:
// the first partial sum above l, 0 when they fit.
func crossing(charges []uint64, l uint64) uint64 {
	var s uint64
	for _, c := range charges {
		s += c
		if s > l {
			return s
		}
	}
	return 0
}

const jtJob = "jtjob"

// jtInject writes on the node's own store a disputed job whose audit jury is anchored: four registered
// jurors whose records differ in size, each with a verdict, and a seat whose miner left the registry.
func jtInject(t *testing.T, c *guardChain, op, payout string) {
	t.Helper()
	ctx := c.headCtx()
	k := c.app.JobsKeeper
	p, err := k.Params.Get(ctx)
	require.NoError(t, err)
	p.DisputeWindow = 0
	require.NoError(t, k.Params.Set(ctx, p))
	enc := strings.Repeat("ab", 32)
	for _, id := range []string{"mA", "mB", "mC"} {
		require.NoError(t, k.Miner.Set(ctx, id, jobstypes.Miner{MinerId: id, Operator: op, Creator: op, Stake: 1_000_000_000_000, EncPubkey: enc}))
	}
	for _, m := range []jobstypes.Miner{
		{MinerId: "mD", Operator: op, Creator: op, Stake: 1000, EncPubkey: enc, Region: "eu"},
		{MinerId: "mE", Operator: op, Creator: op, Stake: 5_000_000_000, EncPubkey: enc, Region: "us-east-1", Demand: 123456},
		{MinerId: "mF", Operator: op, Creator: op, Stake: 1000, EncPubkey: enc, PayoutAddress: payout},
		{MinerId: "mG", Operator: op, Creator: op, Stake: 20000, EncPubkey: enc},
	} {
		require.NoError(t, k.Miner.Set(ctx, m.MinerId, m))
		require.NoError(t, k.Commit.Set(ctx, jtJob+"__verdict__"+m.MinerId, jobstypes.Commit{ResultCommit: "0"}))
	}
	require.NoError(t, k.AuditCommittee.Set(ctx, jtJob, "mD,mE,mF,mG,mZ"))
	require.NoError(t, k.JobPoolFreezeHeight.Set(ctx, jtJob, 1))
	require.NoError(t, k.Job.Set(ctx, jtJob, jobstypes.Job{JobId: jtJob, State: "open+paid+optimistic+disputed", MinerId: "mA", Disputer: op, DisputeHeight: 1}))
}

func jtSignedTx(t *testing.T, c *guardChain, owner sanctionActor, gas uint64, msgs ...sdk.Msg) []byte {
	t.Helper()
	addr, err := sdk.AccAddressFromBech32(owner.address)
	require.NoError(t, err)
	account := c.app.AuthKeeper.GetAccount(c.headCtx(), addr)
	require.NotNil(t, account)
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(1)), c.app.TxConfig(), msgs, sdk.NewCoins(), gas,
		guardChainID, []uint64{account.GetAccountNumber()}, []uint64{0}, owner.key)
	require.NoError(t, err)
	bz, err := c.app.TxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	return bz
}

func TestAdjudicateGasUsedSameOnEveryNode(t *testing.T) {
	state, valSet, actors := freeGenesis(t)
	caller := actors[3]
	op, payout := actors[4].address, actors[5].address
	msg := &jobstypes.MsgAdjudicateDispute{Creator: caller.address, JobId: jtJob}
	at := guardStart.Add(time.Second)
	finalize := func(c *guardChain, tx []byte) *abci.ExecTxResult {
		rsp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
			Height: 2, Time: at, Txs: [][]byte{tx},
			NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
		})
		require.NoError(t, err)
		require.Len(t, rsp.TxResults, 1)
		return rsp.TxResults[0]
	}

	// One node: the handler's charges on the state the block sees, 300 times, then the whole transaction.
	c := freeChainFrom(t, state, valSet)
	jtInject(t, c, op, payout)
	traces := map[string][]uint64{}
	var handlerTotal uint64
	for i := 0; i < 300; i++ {
		ctx, _ := c.headCtx().WithBlockHeight(2).WithBlockTime(at).
			WithHeaderInfo(header.Info{Height: 2, Time: at, ChainID: guardChainID}).CacheContext()
		m := &traceMeter{GasMeter: storetypes.NewInfiniteGasMeter()}
		_, _ = jobskeeper.NewMsgServerImpl(c.app.JobsKeeper).AdjudicateDispute(ctx.WithGasMeter(m), msg)
		traces[fmt.Sprint(m.charges)] = m.charges
		handlerTotal = m.GasConsumed()
	}
	full := finalize(c, jtSignedTx(t, c, caller, 2_000_000, msg))
	require.NoError(t, c.app.Close())
	t.Logf("adjudication with gas enough: code=%d gas=%d log=%q; handler gas=%d, distinct sequences=%d", full.Code, full.GasUsed, full.Log, handlerTotal, len(traces))
	base := uint64(full.GasUsed) - handlerTotal // the transaction's gas outside the handler

	// Gas limits that end inside the handler: where two observed sequences cross a limit at different
	// sums, and three points along the first sequence (the only one, on a deterministic handler).
	keys := make([]string, 0, len(traces))
	for k := range traces {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var limits []uint64
	for i := 0; i < len(keys) && len(limits) < 3; i++ {
		for j := i + 1; j < len(keys) && len(limits) < 3; j++ {
			a, b := traces[keys[i]], traces[keys[j]]
			var s uint64
			for _, x := range a {
				s += x
				if ca, cb := crossing(a, s), crossing(b, s); ca != 0 && cb != 0 && ca != cb {
					limits = append(limits, base+s)
					break
				}
			}
		}
	}
	first := traces[keys[0]]
	var s uint64
	for i, x := range first {
		s += x
		if i == len(first)/4 || i == len(first)/2 || i == 3*len(first)/4 {
			limits = append(limits, base+s)
		}
	}

	// Fresh nodes, same genesis, same injected state, same transaction bytes, at each limit.
	diverged := map[uint64]map[string]int{}
	for _, l := range limits {
		seen := map[string]int{}
		var bz []byte
		for run := 0; run < 16; run++ {
			n := freeChainFrom(t, state, valSet)
			jtInject(t, n, op, payout)
			tx := jtSignedTx(t, n, caller, l, msg)
			if bz == nil {
				bz = tx
			}
			require.True(t, bytes.Equal(bz, tx), "every node receives the same bytes")
			r := finalize(n, tx)
			seen[fmt.Sprintf("code=%d gas=%d", r.Code, r.GasUsed)]++
			n.commit(t)
			require.NoError(t, n.app.Close())
		}
		if len(seen) > 1 {
			diverged[l] = seen
		}
	}
	require.Empty(t, diverged, "the code and GasUsed of the same transaction in the same state must not vary between nodes (limits tried: %d)", len(limits))
	require.Len(t, traces, 1, "the sequence of gas charges of the adjudication must not depend on map order: %d sequences", len(traces))
}
