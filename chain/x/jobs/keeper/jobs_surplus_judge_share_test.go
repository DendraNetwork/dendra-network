package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	"github.com/stretchr/testify/require"
)

// Rule: the accounting check counts the judges' share a job retains as a debt of the jobs module.
//
// msg_server_settle_semantic.go::settleOptimistic retains `fee * judge_share_bps / 10000` in
// HeldJudgeShare beside the four other retained parts, and the module keeps those coins until
// protocol_cut.go::payRetainedCut pays them or refundRetainedCut returns them. A check that forgets the
// share reads them as surplus, so a deficit up to the sum of the retained judges' shares passed
// unseen in every user of accounting_invariant_test.go::jobsSurplus (accounting_checks_test.go and the
// conservation benches).
func TestJobsSurplusCountsTheJudgesShare(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.HeldJudgeShare.Set(f.ctx, "jJudgeShare", 800))

	surplus, err := jobsSurplus(f.ctx, f.keeper, math.NewInt(800))
	require.NoError(t, err, "a balance equal to the retained share backs it exactly")
	require.Zero(t, surplus.Int64())

	surplus, err = jobsSurplus(f.ctx, f.keeper, math.NewInt(799))
	require.ErrorContains(t, err, "jobs underbacked", "one udndr short of the retained judges' share is a deficit")
	require.Equal(t, int64(-1), surplus.Int64())
}
