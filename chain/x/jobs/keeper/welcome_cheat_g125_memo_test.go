package keeper_test

import (
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The lottery's memo of jury pools (audit_committee.go::juryPools) is keyed by the pool anchor, the judge and the
// embedder. Two jobs of one call frozen at the same anchor on the same judge but on two embedders have two pools:
// a full jury serves the first one's embedder, nobody the second's. The first is drawn at 10000; the second keeps
// the ordinary rate and, undrawn at it, is paid. A memo keyed without the embedder would hand the second the
// first one's pool, draw it at 10000 and seat jurors that cannot compare its answer.
func TestG125TheMemoKeepsTwoEmbeddersApart(t *testing.T) {
	f := initFixture(t)
	g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	for _, id := range g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize)) {
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		m.Served = []types.ServedModel{{ModelId: "g125-judge", SinceHeight: 0}, {ModelId: "g125-embed-a", SinceHeight: 0}}
		require.NoError(t, f.keeper.Miner.Set(f.ctx, id, m))
	}
	w := welcomeMiner(t, f, 1, 0)
	ordinary := g125Ordinary(r189NewcomerMaxFee)
	served, unserved := g125Undrawn("ea", ordinary), g125Undrawn("eb", ordinary)
	require.Less(t, served, unserved, "premise: the served job comes first in the lottery's walk")
	for id, embed := range map[string]string{served: "g125-embed-a", unserved: "g125-embed-b"} {
		g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
		job, err := f.keeper.Job.Get(f.ctx, id)
		require.NoError(t, err)
		job.JudgeModelId, job.EmbedModelId = "g125-judge", embed
		require.NoError(t, f.keeper.Job.Set(f.ctx, id, job))
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(welcomeHeight, id)))
	}

	// One call of the lottery for both jobs, so that the second reads the memo the first filled.
	require.NoError(t, f.keeper.RunOptimisticAuditForTest(f.ctx, welcomeHeight, g125Seed))

	first, err := f.keeper.Job.Get(f.ctx, served)
	require.NoError(t, err)
	require.Contains(t, first.State, "disputed", "a full jury serves its embedder: drawn at 10000")
	second, err := f.keeper.Job.Get(f.ctx, unserved)
	require.NoError(t, err)
	require.NotContains(t, second.State, "disputed", "nobody serves its embedder: the ordinary rate, undrawn")
	_, err = f.keeper.AuditCommittee.Get(f.ctx, unserved)
	require.Error(t, err, "no jury anchored for it")
	has, err := f.keeper.HeldFee.Has(f.ctx, unserved)
	require.NoError(t, err)
	require.False(t, has, "released: paid")
}
