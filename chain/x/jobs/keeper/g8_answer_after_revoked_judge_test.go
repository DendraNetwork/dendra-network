package keeper_test

import (
	"fmt"
	"testing"

	"cosmossdk.io/core/header"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, follow-up s1, F1 of the money review of s1: an answer given after the revocation of the job's judge.
// The audit of such an answer can only close as never audited (audit_judge_revoked.go), so a primary that
// answers after the revocation knows it will be paid unchecked: under an armed registry and the optimistic
// settlement, an answer or a re-inference on a job whose frozen judge is revoked is refused, and the job
// ends by expiry with its escrow returned in full. A primary that answered before the revocation is still
// paid. The first bench is the reviewer's bench, kept outside this tree, turned into the rule.

// f1World opens job `jobId` under the armed registry of g8Fixture, settles optimistically with every job
// drawn (a newcomer under probation), and returns the primary.
func f1World(t *testing.T, jobId string) (*fixture, sdk.Context, types.MsgServer, string, map[string]string, string) {
	t.Helper()
	f, ctx, srv, client, ops := g8Fixture(t)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: jobId, Fee: 500, ModelId: omText})
	require.NoError(t, err)
	g8Optimistic(t, f, ctx)
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.AuditSampleBps = 10000
	p.AuditResolveTimeout = 20
	p.AuditUnwindBlocks = 40
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	return f, ctx, srv, client, ops, g8Committee(t, f, ctx, jobId, ops)[0]
}

func f1Answer(srv types.MsgServer, ctx sdk.Context, h int64, ops map[string]string, jobId, prim string) error {
	_, err := srv.CreateCommit(ctx.WithBlockHeight(h), g8Vec(ops[prim], jobId+"__"+prim, omText, testModelSha(omText), testConfigHash(omText)))
	return err
}

func f1Blocks(t *testing.T, f *fixture, ctx sdk.Context, from, to int64) {
	t.Helper()
	for h := from; h <= to; h++ {
		require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(h).
			WithHeaderInfo(header.Info{Height: h, AppHash: []byte(fmt.Sprintf("ah-f1-%d", h))})))
	}
}

// The reviewer's path: the job opens at 10 with the judge in force, the judge alone is revoked at 12, the
// primary answers at 13. The answer is refused, nothing settles, and the expiry refunds the client in full
// with no operator paid or slashed. Before the fix the answer was accepted, settled at 14, and its audit
// closed as never audited: the primary's operator +400, the client +0.
func TestG8S1F1_AnAnswerAfterTheJudgeRevocationIsRefusedAndRefunded(t *testing.T) {
	f, ctx, srv, client, ops, prim := f1World(t, "f1a")
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64() + 500 // the escrow taken at opening
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	g8Revoke(f, omJudge, 12) // the judge only: the text model stays in force
	err := f1Answer(srv, ctx, 13, ops, "f1a", prim)
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "an answer no judge could ever check is refused")
	require.ErrorContains(t, err, "judge")
	require.False(t, g8Stored(t, f, ctx, "f1a__"+prim), "the refused answer is not stored")
	_, err = srv.SettleSemantic(ctx.WithBlockHeight(14), &types.MsgSettleSemantic{Creator: client, JobId: "f1a"})
	require.ErrorContains(t, err, "primary commit missing")
	g8Expire(t, f, ctx, g8Due(t, f, ctx, "f1a"))
	g8Refunded(t, f, ctx, "f1a", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
}

// The twin with the judge in force: the same answer at 13 is accepted and settles at 14. The refusal above
// comes from the judge's revocation, nothing else.
func TestG8S1F1_AnAnswerWithTheJudgeInForceIsAccepted(t *testing.T) {
	f, ctx, srv, client, ops, prim := f1World(t, "f1b")
	require.NoError(t, f1Answer(srv, ctx, 13, ops, "f1b", prim))
	_, err := srv.SettleSemantic(ctx.WithBlockHeight(14), &types.MsgSettleSemantic{Creator: client, JobId: "f1b"})
	require.NoError(t, err)
	job, err := f.keeper.Job.Get(ctx, "f1b")
	require.NoError(t, err)
	require.Contains(t, job.State, "+paid+optimistic")
}

// A3 unchanged: the primary answered at 11, before the revocation of the judge at 12, without knowing it
// was coming. It settles at 13 and its audit closes as never audited: the held pay goes to the primary,
// the client gets nothing back, no stake is touched.
func TestG8S1F1_APrimaryThatAnsweredBeforeTheRevocationIsStillPaid(t *testing.T) {
	f, ctx, srv, client, ops, prim := f1World(t, "f1c")
	clientAcc := g8Acc(t, f, client)
	opAcc := g8Acc(t, f, ops[prim])
	stakesBefore := g8Stakes(t, f, ops)
	require.NoError(t, f1Answer(srv, ctx, 11, ops, "f1c", prim))
	g8Revoke(f, omJudge, 12)
	_, err := srv.SettleSemantic(ctx.WithBlockHeight(13), &types.MsgSettleSemantic{Creator: client, JobId: "f1c"})
	require.NoError(t, err, "a settlement reads no revocation")
	held, err := f.keeper.HeldFee.Get(ctx, "f1c")
	require.NoError(t, err)
	require.Positive(t, held, "premise: the miner part is held")
	opBefore := f.bank.balOf(opAcc).AmountOf("udndr").Int64()
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	f1Blocks(t, f, ctx, 14, 400)
	job, err := f.keeper.Job.Get(ctx, "f1c")
	require.NoError(t, err)
	require.Contains(t, job.State, "+resolved+judgerevoked")
	require.Equal(t, opBefore+int64(held), f.bank.balOf(opAcc).AmountOf("udndr").Int64(), "the held pay is released to the primary")
	require.Equal(t, clientBefore, f.bank.balOf(clientAcc).AmountOf("udndr").Int64(), "the client is not refunded")
	require.Equal(t, stakesBefore, g8Stakes(t, f, ops), "no stake is touched")
}

// The rule belongs to the optimistic settlement, the only one an audit decides: in redundant mode the
// committee's answers are compared to each other, and an answer after the judge's revocation is accepted.
func TestG8S1F1_ARedundantJobStillTakesAnswersAfterTheJudgeRevocation(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "f1d", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	members := g8Committee(t, f, ctx, "f1d", ops)
	g8Revoke(f, omJudge, 12)
	require.NoError(t, f1Answer(srv, ctx, 13, ops, "f1d", members[0]))
}

// A judge the registry no longer holds (a hand-written genesis import) is no more servable than a revoked
// one: the answer is refused, fail-closed, and the job ends by expiry.
func TestG8S1F1_AnAnswerOnAJobWhoseJudgeIsGoneIsRefused(t *testing.T) {
	f, ctx, srv, _, ops, prim := f1World(t, "f1g")
	delete(f.modelReg.models, omJudge)
	err := f1Answer(srv, ctx, 13, ops, "f1g", prim)
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	require.ErrorContains(t, err, "judge")
}

// The registry disarmed: no model is checked on a commit, the judge's revocation included.
func TestG8S1F1_ADisarmedRegistryLeavesTheAnswerAlone(t *testing.T) {
	f, ctx, srv, _, ops, prim := f1World(t, "f1e")
	g8Revoke(f, omJudge, 12)
	g8Armed(t, f, ctx, false)
	require.NoError(t, f1Answer(srv, ctx, 13, ops, "f1e", prim))
}

// The expiry's criterion reads the same rule (job_models.go::answersClosed): under the optimistic
// settlement and an armed registry, a job whose judge is revoked takes no answer any more; with the judge
// in force, under the redundant settlement or a disarmed registry, it still does.
func TestG8S1F1_AnswersCloseWithTheJudgeUnderTheOptimisticSettlement(t *testing.T) {
	f, ctx, _, _, _, _ := f1World(t, "f1f")
	closed := func() bool {
		job, err := f.keeper.Job.Get(ctx, "f1f")
		require.NoError(t, err)
		p, err := f.keeper.Params.Get(ctx)
		require.NoError(t, err)
		return f.keeper.AnswersClosedForTest(ctx, p, job)
	}
	require.False(t, closed(), "judge in force")
	g8Revoke(f, omJudge, 12)
	require.True(t, closed(), "judge revoked, optimistic, armed")
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.VerificationMode = 0
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	require.False(t, closed(), "judge revoked, redundant")
	p.VerificationMode = 1
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	g8Armed(t, f, ctx, false)
	require.False(t, closed(), "judge revoked, registry disarmed")
}

// The re-inference (`<job>__redo__<miner>`) this file refused after the judge's revocation is retired since
// G154 and refused on its key whatever the judge (g154_sealed_embedding_test.go::TestG154RedoReCommitIsRefused).
