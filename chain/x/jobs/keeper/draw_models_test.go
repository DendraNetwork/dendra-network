package keeper_test

import (
	"sort"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

const dmFreeze = uint64(9)

// serve sets the served list of a miner, every model dated `since`.
func serve(t *testing.T, f *fixture, m types.Miner, since int64, ids ...string) {
	t.Helper()
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	m.Served = nil
	for _, id := range sorted {
		m.Served = append(m.Served, types.ServedModel{ModelId: id, SinceHeight: since})
	}
	require.NoError(t, gvSetMiner(f, f.ctx, m.MinerId, m))
}

// drawFixture seeds seven miners that differ only by the models they listed, and a job frozen at
// height 9 on the text model, the judge and the embedder.
func drawFixture(t *testing.T, models bool) (*fixture, map[string]string) {
	t.Helper()
	f := initFixture(t)
	names := map[string]string{}
	add := func(name string, seed byte, since int64, ids ...string) {
		m := registeredMiner(t, seed, 1000)
		serve(t, f, m, since, ids...)
		names[m.MinerId] = name
	}
	add("full", 10, 0, omText, omEmbed, omJudge)
	add("full2", 20, 9, omText, omEmbed, omJudge)
	add("textOnly", 30, 0, omText)
	add("embedOnly", 40, 0, omEmbed)
	add("judgeEmbed", 50, 0, omJudge, omEmbed)
	add("judgeOnly", 80, 0, omJudge)
	add("late", 60, 10, omText, omEmbed, omJudge)
	add("nothing", 70, 0)
	job := types.Job{JobId: "dj", State: "open", Fee: 1000}
	if models {
		job.ModelId, job.JudgeModelId, job.EmbedModelId = omText, omJudge, omEmbed
	}
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "dj", dmFreeze))
	require.NoError(t, f.keeper.Job.Set(f.ctx, "dj", job))
	require.NoError(t, f.keeper.Beacon.Set(f.ctx, "dj", types.Beacon{JobId: "dj", Seed: "public-seed"}))
	return f, names
}

func namesOf(ids []string, names map[string]string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, names[id])
	}
	sort.Strings(out)
	return out
}

// The work draw seats only the miners that listed the job's model and embedder by the pool anchor.
func TestWorkDrawOnlyServersOfTheModel(t *testing.T) {
	f, names := drawFixture(t, true)
	got, err := f.keeper.AssignedCommitteeOrderedForTest(f.ctx, "dj", 10)
	require.NoError(t, err)
	require.Equal(t, []string{"full", "full2"}, namesOf(got, names),
		"a miner without the model, without the embedder, or that listed them after the anchor is never drawn")

	// A job opened while the registry was not enforced names no model: every miner is drawable.
	f, names = drawFixture(t, false)
	got, err = f.keeper.AssignedCommitteeOrderedForTest(f.ctx, "dj", 10)
	require.NoError(t, err)
	require.Len(t, got, 8)
}

// A model listed after the pool anchor does not enter a draw whose seed is public.
func TestServedAddedAfterFreezeNotDrawn(t *testing.T) {
	f, names := drawFixture(t, true)
	got, err := f.keeper.AssignedCommitteeOrderedForTest(f.ctx, "dj", 10)
	require.NoError(t, err)
	require.NotContains(t, namesOf(got, names), "late", "listed at 10, after the anchor at 9")
	require.Contains(t, namesOf(got, names), "full2", "listed at 9, the anchor itself")
}

// The audit jury seats only the miners that listed the job's judge and embedder by the anchor.
func TestJuryDrawOnlyJudgesOfTheJob(t *testing.T) {
	f, names := drawFixture(t, true)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(20)
	got, err := f.keeper.DrawAuditCommitteeForTest(ctx, "public-seed", "dj", "", "")
	require.NoError(t, err)
	require.Equal(t, []string{"full", "full2", "judgeEmbed"}, namesOf(got, names))
}

// G154 retired the re-commit: a redo seat votes `<job>__redo__verdict__<m>` with the job's judge, as an audit
// seat does (job_models.go::commitModelAllowed names the judge for that key). The redo jury is therefore drawn
// among the miners that listed the job's judge and embedder by the anchor (job_models.go::servesAudit), outside
// the original work committee. The fixture holds servers of the work model that are no judges (textEmbed) and
// judges that do not serve the work model (judgeEmbed, judgeEmbedX), so the two predicates give two different
// seatings, and only the judges' is accepted.
func TestRedoDrawOnlyJudgesOfTheJob(t *testing.T) {
	f, names := drawFixture(t, true)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.WorkCommitteeSize = 3
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	for i := byte(0); i < 4; i++ {
		te := registeredMiner(t, 100+i*10, 1000)
		serve(t, f, te, 0, omText, omEmbed)
		names[te.MinerId] = "textEmbed"
		je := registeredMiner(t, 150+i*10, 1000)
		serve(t, f, je, 0, omJudge, omEmbed)
		names[je.MinerId] = "judgeEmbedX"
	}
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(20)
	orig, err := f.keeper.AssignedCommitteeOrderedForTest(ctx, "dj", 3)
	require.NoError(t, err)
	require.Len(t, orig, 3, "six servers of the work model at the anchor: a full work committee")
	inOrig := map[string]bool{}
	for _, id := range orig {
		inOrig[id] = true
	}
	// Every judge of the job at the anchor, less the original committee. Fewer than the 15 seats, so the draw
	// seats them all and the comparison is exact.
	var want []string
	for id, name := range names {
		switch name {
		case "full", "full2", "judgeEmbed", "judgeEmbedX":
			if !inOrig[id] {
				want = append(want, id)
			}
		}
	}
	sort.Strings(want)

	// The redo draw needs a seed it can trust: the block hash of the dispute height.
	require.NoError(t, f.keeper.SetBlockHash(ctx, 20, []byte("block-hash-at-20")))
	require.NoError(t, f.keeper.AnchorRedoCommitteeForTest(ctx, "dj", "", ""))
	raw, err := f.keeper.AuditCommittee.Get(ctx, keeper.RedoAnchorKeyForTest("dj"))
	require.NoError(t, err, "judges of the job outside the work committee: a redo jury is anchored")
	seated := strings.Split(raw, ",")
	for _, id := range seated {
		require.NotEqual(t, "textEmbed", names[id], "a server of the work model that is no judge cannot vote a redo verdict")
		require.False(t, inOrig[id], "the original committee does not judge its own result again")
	}
	got := append([]string(nil), seated...)
	sort.Strings(got)
	require.Equal(t, want, got, "the redo jury is the job's judges at the anchor, less the original committee")
	require.Contains(t, namesOf(seated, names), "judgeEmbedX", "a judge that does not serve the work model sits")
}

// A job naming a model opens only if the pool it freezes holds servers of that model.
func TestOpenJobRefusedWhenNoServerOfTheModel(t *testing.T) {
	f := initFixture(t)
	pool := seedJurorPool(t, f, 5)
	ctx, srv, client := armedRegistry(t, f)
	// The jurors serve the judge and the embedder, nobody serves the text model.
	for _, m := range pool {
		serve(t, f, m, 0, omJudge, omEmbed)
	}
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "j", Fee: 500, ModelId: omText})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.Contains(t, err.Error(), omText, "the refusal names the model")

	// One server of the text model and its embedder: the default min_model_pool (0, one server) is met.
	serve(t, f, pool[0], 0, omJudge, omEmbed, omText)
	_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "j", Fee: 500, ModelId: omText})
	require.NoError(t, err)

	// min_model_pool 2: one server is not enough.
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.MinModelPool = 2
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	_, err = srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "j2", Fee: 500, ModelId: omText})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
}

// The jurors counted at opening are the servers of the job's judge and embedder.
func TestOpenJobRefusedWhenTooFewJudgesOfTheJob(t *testing.T) {
	f := initFixture(t)
	pool := seedJurorPool(t, f, 5)
	ctx, srv, client := armedRegistry(t, f)
	for i, m := range pool {
		if i == 0 {
			serve(t, f, m, 0, omText, omEmbed) // the server of the text model, not a judge
			continue
		}
		serve(t, f, m, 0, omJudge, omEmbed, omText)
	}
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "j", Fee: 500, ModelId: omText})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "four judges of the job, five needed")
}
