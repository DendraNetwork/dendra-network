package keeper_test

import (
	"context"
	"fmt"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G99, the cost bench. Jobs never leave the store, and four walks on the consensus path read every job
// ever opened: the unbonding maturity of the end blocker (stake_queue.go::obligationFreezeFloor), the exit
// and eviction guard (miner_vitality.go::hasOpenObligation), the open fees every work draw and every
// OpenJob read (stake.go::openJobFees), and the escrowed bonds of the HeldSummary query. A finished job
// (paid and released, refunded at expiry, resolved) answers none of them, so the history a miner has
// already settled must cost them nothing, whatever its length.

// finishedStates are the states a job ends in, one of each kind: paid without a dispute (optimistic,
// k=3 settlement, finalised then paid), refunded at expiry, and resolved after a dispute.
var finishedStates = []string{
	"open+paid+optimistic",
	"open+settled",
	"open+finalized+paid",
	"open+expired+refunded",
	"open+paid+optimistic+disputed+resolved+vindicated+quorum",
	"open+paid+optimistic+disputed+resolved+clawed+quorum",
}

// seedFinishedJobs writes n finished jobs served by the miner: its work committee, its commit, its
// primary seat. That is the history an honest miner leaves behind.
func seedFinishedJobs(t *testing.T, f *fixture, n int, miner string) {
	t.Helper()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("done-%05d", i)
		job := types.Job{JobId: id, MinerId: miner, Fee: 1000, DisputeBond: 7, State: finishedStates[i%len(finishedStates)]}
		require.NoError(t, f.keeper.Job.Set(f.ctx, id, job))
		require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, id, miner))
		require.NoError(t, f.keeper.Commit.Set(f.ctx, id+"__"+miner, types.Commit{JobId: id, ResultCommit: "r"}))
		require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, id, 4))
	}
}

// seedLiveJobs writes n jobs still in flight for another miner: served and unsettled, or paid and under
// dispute with its bond escrowed. They are what the walks exist for, and they must still be read.
func seedLiveJobs(t *testing.T, f *fixture, n int, miner string) {
	t.Helper()
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("live-%05d", i)
		job := types.Job{JobId: id, MinerId: miner, Fee: 100, State: "open"}
		if i%2 == 1 {
			job.State, job.DisputeBond = "open+paid+optimistic+disputed", 50
		}
		require.NoError(t, f.keeper.Job.Set(f.ctx, id, job))
		require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, id, miner))
		require.NoError(t, f.keeper.Commit.Set(f.ctx, id+"__"+miner, types.Commit{JobId: id, ResultCommit: "r"}))
		require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, id, 4))
	}
}

type walkCosts struct{ mature, obligation, openFees, heldSummary uint64 }

// measureWalks builds a chain with `finished` jobs of a miner that withdraws, and `live` jobs of another,
// then measures the gas of each walk. Every reading is also checked, so a cheap walk that answers wrong
// cannot pass.
func measureWalks(t *testing.T, finished, live int) walkCosts {
	t.Helper()
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	m, _ := stakeMiner(t, f, 1, 1000)
	other, _ := stakeMiner(t, f, 60, 1000)
	seedFinishedJobs(t, f, finished, m.MinerId)
	seedLiveJobs(t, f, live, other.MinerId)
	res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1})
	require.NoError(t, err)
	at(f, 6, res.CompletionTime)

	gas := func(fn func(ctx context.Context)) uint64 {
		ctx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
		fn(ctx)
		return ctx.GasMeter().GasConsumed()
	}
	var c walkCosts
	c.obligation = gas(func(ctx context.Context) {
		open, err := f.keeper.HasOpenObligationForTest(ctx, m.MinerId)
		require.NoError(t, err)
		require.False(t, open, "a settled history holds nothing")
		open, err = f.keeper.HasOpenObligationForTest(ctx, other.MinerId)
		require.NoError(t, err)
		require.Equal(t, live > 0, open, "a job in flight holds its miner")
	})
	c.openFees = gas(func(ctx context.Context) {
		fees, err := f.keeper.OpenJobFeesForTest(ctx, "")
		require.NoError(t, err)
		require.Zero(t, fees[m.MinerId], "a settled history is no open fee")
		require.Equal(t, uint64(100*live), fees[other.MinerId], "every job in flight is an open fee")
	})
	c.heldSummary = gas(func(ctx context.Context) {
		resp, err := keeper.NewQueryServerImpl(f.keeper).HeldSummary(ctx, &types.QueryHeldSummaryRequest{})
		require.NoError(t, err)
		require.Equal(t, uint64(50*(live/2)), resp.BondEscrowedTotal, "only an open dispute escrows its bond")
	})
	c.mature = gas(func(ctx context.Context) {
		require.NoError(t, f.keeper.MatureUnbondingForTest(ctx))
	})
	require.Zero(t, queuedOf(t, f, m.MinerId), "the due entry of a miner with a settled history is paid")
	return c
}

// The bench itself: 2 000 finished jobs cost each walk nothing more than none. Measured before the index
// (base 805324c): every walk grew with the history, the maturity by about 1 370 gas a finished job.
func TestJobHistoryDoesNotRaiseTheConsensusWalks(t *testing.T) {
	base, hist := measureWalks(t, 0, 4), measureWalks(t, 2000, 4)
	t.Logf("4 live jobs; with 0 then 2000 finished jobs: maturity %d -> %d, obligation %d -> %d, open fees %d -> %d, held summary %d -> %d",
		base.mature, hist.mature, base.obligation, hist.obligation, base.openFees, hist.openFees, base.heldSummary, hist.heldSummary)
	require.Equal(t, base.mature, hist.mature, "the end blocker's maturity reads the finished jobs")
	require.Equal(t, base.obligation, hist.obligation, "the exit and eviction guard reads the finished jobs")
	require.Equal(t, base.openFees, hist.openFees, "every work draw reads the finished jobs")
	require.Equal(t, base.heldSummary, hist.heldSummary, "the held summary reads the finished jobs")
}

// The bench is not empty: the jobs still in flight are read, and cost what they are. Without this, a walk
// that read nothing at all would pass the bench above (its readings would fail first, but the cost side
// is checked here too).
func TestLiveJobsStillCostTheirWalks(t *testing.T) {
	few, many := measureWalks(t, 0, 2), measureWalks(t, 0, 200)
	t.Logf("2 then 200 live jobs: maturity %d -> %d, obligation %d -> %d, open fees %d -> %d, held summary %d -> %d",
		few.mature, many.mature, few.obligation, many.obligation, few.openFees, many.openFees, few.heldSummary, many.heldSummary)
	require.Greater(t, many.openFees, few.openFees)
	require.Greater(t, many.heldSummary, few.heldSummary)
}
