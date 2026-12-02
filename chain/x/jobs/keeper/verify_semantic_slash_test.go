package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The S2 verification handler slashes, and its judging body had never run.
//
// Coverage showed 58 of the 95 statements of `msg_server_verify_semantic.go` at count 0. The two early
// refusals were exercised (`double_settlement_guard_test.go` drives the optimistic-mode refusal and the
// already-settled one). What had never run is the body that judges: the committee walk, the
// strict-majority computation, the outlier slash and its trace, plus the error branches.
//
// Four of the five guards the handler's header documents live in that body: full committee, strict
// majority, fixed threshold, and anti-replay after a verdict. The cases below cross each of them.
//
// What it decided: a committee of three, a strict cosine majority, and every outlier lost
// `slash_leak_bps` of its stake. There was no payment there, only punishment, so a wrong guard cost an
// honest miner 80 % of its bond.
//
// Since G154 the handler is retired: the chain holds no embedding to compare, and VerifySemantic refuses
// every job before reading it (TestG154RedundantSemanticSettlementIsRetired). The cases that judged
// through it (the outlier slash and its trace, the anti-replay) now pin the same money on FinalizeJob,
// the k=3 judge that remains (settle_semantic_money_test.go). The two guards below, a strict majority of the
// assigned committee, complete or not, are FinalizeJob's too, and are pinned on it; the optimistic-mode refusal is
// double_settlement_guard_test.go::TestFinalizeJobRefusedInOptimisticMode.

// vsJob wires a job plus a full committee of commits, each carrying the embedding hash of the given vector
// (fixtureResultFor, the form a primary commit takes since G154).
func vsJob(t *testing.T, f *fixture, jobID string, commits map[string]string) {
	t.Helper()
	for id, c := range commits {
		require.NoError(t, gvSetMiner(f, f.ctx, id, types.Miner{
			MinerId: id, Creator: ssAddr20(t, f, "creator-"+id), Operator: ssAddr20(t, f, "operator-"+id),
			Stake: 1000,
		}))
		key := jobID + "__" + id
		require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key, ResultCommit: fixtureResultFor(key, c)}))
	}
	require.NoError(t, gvSetJob(f, f.ctx, jobID, types.Job{JobId: jobID, Fee: 10000}))
}

// No strict majority, nobody slashed. This is the guard that "rules out an arbitrary slash": three distinct
// answers must punish no one.
func TestFinalizeJobSlashesNobodyWithoutAStrictMajority(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	vsJob(t, f, "jVSNo", map[string]string{"na": "1,0,0", "nb": "0,1,0", "nc": "0,0,1"})

	_, err := srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{
		Creator: ssAddr20(t, f, "anyone-vs"), JobId: "jVSNo",
	})
	require.ErrorContains(t, err, "no strict majority", "no strict majority must refuse, not slash")

	for _, id := range []string{"na", "nb", "nc"} {
		m, mErr := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, mErr)
		require.Equal(t, uint64(1000), m.Stake, "nobody is slashed when no majority forms (%s)", id)
	}
	job, err := f.keeper.Job.Get(f.ctx, "jVSNo")
	require.NoError(t, err)
	require.NotContains(t, job.State, "+finalized", "and the job is not marked finalized on a refusal")
	require.Empty(t, job.SlashRecords)
}

// An incomplete committee whose answers split is refused. The majority is of the assigned committee, not of the
// answers present (msg_server_finalize_job.go): one answer out of three is no majority, so a member that answers
// next to a single honest peer cannot get that peer slashed on the sort order of two commits.
func TestFinalizeJobRefusesASplitIncompleteCommittee(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	vsJob(t, f, "jVSInc", map[string]string{"ia": "1,2,3", "ib": "4,5,6", "ic": "7,8,9"})
	require.NoError(t, f.keeper.Commit.Remove(f.ctx, "jVSInc__ic"))

	_, err := srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{
		Creator: ssAddr20(t, f, "anyone-vs"), JobId: "jVSInc",
	})
	require.ErrorContains(t, err, "no strict majority", "two split answers out of three must not judge")

	for _, id := range []string{"ia", "ib", "ic"} {
		m, mErr := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, mErr)
		require.Equal(t, uint64(1000), m.Stake)
	}
	job, err := f.keeper.Job.Get(f.ctx, "jVSInc")
	require.NoError(t, err)
	require.NotContains(t, job.State, "+finalized")
}
