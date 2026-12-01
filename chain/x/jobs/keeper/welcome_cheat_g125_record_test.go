package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// g125RedundantWelcome reads, in the redundant mode the settlement paths run in, what the welcome gives a miner
// without stake: the entry weight in the work draw, and the newcomer rules (there every job is covered).
func g125RedundantWelcome(t *testing.T, f *fixture, id string) (weight uint64, restricted bool) {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	return f.keeper.DrawWeightForTest(f.ctx, id, m, p), f.keeper.RestrictedMinerForTest(f.ctx, id, m, p)
}

// A conviction that takes nothing still leaves a slash record, so that a dispute can overturn it and give the
// welcome back: the restitution walks job.SlashRecords (slash_miner.go::minerSlash.note records every cheating
// conviction). The reachable case is the outlier of a FinalizeJob (msg_server_finalize_job.go, recordZero), a
// miner the phase welcomes with no stake and no held pay. It was the outlier of a redundant semantic settlement,
// retired since G154, and the fresh jury that cleared such an outlier (AdjudicateDispute) compared embeddings and
// is retired with it: AdjudicateDispute refuses the job (g154_sealed_embedding_test.go::
// TestG154OpenRedoJuryVotesByItsVerdicts). An audit conviction never gets this far: it resolves its job at once,
// and every restitution path refuses a resolved job. Overturned by the authority (ResolveDispute), the welcome
// comes back.
func TestG125AZeroConvictionIsRecordedSoItCanBeOverturned(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	for _, id := range []string{"ka", "kb", "kc"} {
		hpMiner(t, f, id, 0)
	}
	p := hpSet(t, f, func(p *types.Params) { p.DisputeWindow, p.DisputeBond = 10, 1000 })
	srv := keeper.NewMsgServerImpl(f.keeper)
	w, r := g125RedundantWelcome(t, f, "kc")
	require.Equal(t, p.StakeOrZero().ZeroStakeDrawWeightUdndr, w, "premise: welcomed")
	require.True(t, r, "premise: welcomed")

	hpFinalizeThenPay(t, f, srv)
	job, err := f.keeper.Job.Get(f.ctx, "j2")
	require.NoError(t, err)
	require.Equal(t, []types.SlashRecord{{MinerId: "kc"}}, job.SlashRecords, "a record of nothing taken")
	w, _ = g125RedundantWelcome(t, f, "kc")
	require.Zero(t, w, "convicted: no weight without stake")

	disp := hpDisputer(t, f, p.DisputeBond)
	_, err = srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "j2"})
	require.NoError(t, err)
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "j2", Upheld: true})
	require.NoError(t, err)
	w, r = g125RedundantWelcome(t, f, "kc")
	require.Equal(t, p.StakeOrZero().ZeroStakeDrawWeightUdndr, w, "overturned: welcomed again")
	require.True(t, r, "overturned: welcomed again")
}

// F1 (a re-adjudication that clears a recorded outlier upholds the dispute) pinned the restitution of a redundant
// conviction by AdjudicateDispute, retired since G154 with the comparison of embeddings it ran; the refusal is
// pinned by g154_sealed_embedding_test.go::TestG154OpenRedoJuryVotesByItsVerdicts.

// A job whose primary cannot be read (a vanished miner) is audited at the high rate when a full jury can sit:
// an unknown primary is no licence to audit less (audit_sampling.go::welcomeAuditArmed, rule of zero).
func TestG125AnUnreadablePrimaryArmsTheHighRate(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize))
	g125Job(t, f, "gone", "g125-gone", r189NewcomerMaxFee, g125MinerNet)
	_, err := f.keeper.Miner.Get(f.ctx, "g125-gone")
	require.Error(t, err, "premise: no such miner")
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "gone"))
}

// A staked newcomer the phase does not welcome keeps the newcomer's cap alone in its first week, whatever its
// stake covers; a welcomed miner past its first week takes, beyond the cap, the jobs its own stake covers
// (stake.go::restrictedMiner, coversJob). The withdrawal of G125 rewrote how the two flags are read: they stay apart.
func TestG125NewcomerAndWelcomeFlagsStayApart(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	n := g125Newcomer(t, f, 1, r189MinStake)
	w := welcomeMiner(t, f, 2, 20*dndr)
	over := r189NewcomerMaxFee + 1
	require.Less(t, keeper.NashMinStakeForTest(over, p), r189MinStake, "premise: min_stake covers a job past the cap")
	require.Less(t, keeper.NashMinStakeForTest(over, p), 20*dndr, "premise: 20 DNDR cover a job past the cap")
	require.False(t, f.keeper.CoversJobForTest(f.ctx, n.MinerId, n, p, over), "a newcomer: the cap alone")
	require.True(t, f.keeper.CoversJobForTest(f.ctx, w.MinerId, w, p, over), "welcomed, not a newcomer: its stake covers it")
}
