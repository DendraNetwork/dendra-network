package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// s14 (R171): a miner takes a new job only if its own stake makes cheating lose over all its open jobs, this
// one included, not job by job. The same sum is read by the draw (committee.go::deriveCommitteeOrdered) and by
// OpenJob's guard (stake.go::nashCovered), on the shared candidacy (committee.go::drawEligibleAt).
func TestStakeNashCoversTheOpenJobsTogether(t *testing.T) {
	f := initFixture(t)
	p, _ := f.keeper.Params.Get(f.ctx)
	p.VerificationMode, p.AuditSampleBps, p.SlashLeakBps = 1, 1000, 8000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	fee := 10 * dndr
	one, two := keeper.NashMinStakeForTest(fee, p), keeper.NashMinStakeForTest(2*fee, p)
	require.Less(t, one, two)
	at(f, 41, 1_000_000)
	m, _ := stakeMiner(t, f, 1, one) // covers one job of this fee, not two
	for _, j := range []string{"a", "b"} {
		require.NoError(t, f.keeper.Job.Set(f.ctx, j, types.Job{JobId: j, Fee: fee, State: "open"}))
		require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, j, 40))
	}

	// Alone, each job passes the guard and draws the miner.
	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, fee))
	drawn, err := f.keeper.DeriveCommitteeForReview(f.ctx, "a", 1)
	require.NoError(t, err)
	require.Equal(t, []string{m.MinerId}, drawn)

	// Once the miner holds job a, the two together do not pass: job b draws nobody, and OpenJob refuses it.
	f.keeper.AnchorWorkCommitteeForTest(f.ctx, "a")
	require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, fee), "the stake covers one open job, not two")
	drawn, err = f.keeper.DeriveCommitteeForReview(f.ctx, "b", 1)
	require.NoError(t, err)
	require.Empty(t, drawn, "the draw reads the same sum")

	// Paid with its fee still held, job a can still be lost to a slash: it still counts.
	setState := func(state string) {
		ja, _ := f.keeper.Job.Get(f.ctx, "a")
		ja.State = state
		require.NoError(t, f.keeper.Job.Set(f.ctx, "a", ja))
	}
	setState("open+paid+optimistic")
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "a", fee))
	require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, fee), "a paid job whose fee is held is still open")
	// Released, or refunded, it no longer counts, and job b draws the miner again.
	require.NoError(t, f.keeper.HeldFee.Remove(f.ctx, "a"))
	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, fee), "a paid job whose fee was released is closed")
	setState("open+expired+refunded")
	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, fee), "a refunded job is closed")
	drawn, err = f.keeper.DeriveCommitteeForReview(f.ctx, "b", 1)
	require.NoError(t, err)
	require.Equal(t, []string{m.MinerId}, drawn)
}
