package keeper_test

import (
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, A1 of the money review: a job that can no longer settle is refunded in full to its client at its
// expiry, and a job that can still settle never is. The expiry used to count a job as served as soon as any
// member of its work committee had committed, while the settlements pay on another criterion: the
// primary's commit in optimistic mode (settleOptimistic), the whole committee otherwise (SettleSemantic,
// Payout). After a revocation the missing commits can never come, and the fee stayed in the module for
// good, still charged to the coverage of the three members. A member that committed on a job refunded this
// way is neither paid nor slashed.

// g8Retries is how many retries after the appointment g8Expire drives, 1 000 blocks apart
// (job_expiry.go::jobExpiryRetryBlocks): enough to see a rescheduled job stay rescheduled.
const g8Retries = 3

// g8Vec is a commit whose result is a vector the settlements can read (parseIntVec).
func g8Vec(op, key, model, weights, config string) *types.MsgCreateCommit {
	return &types.MsgCreateCommit{Creator: op, JobId: key, PromptCommit: "p", ResultCommit: fixtureResultFor(key, "1,2,3"), Kind: "semantic",
		ModelId: model, WeightsHash: weights, ConfigHash: config, AnswerHash: fixtureAnswerHash(key)}
}

func g8Revoke(f *fixture, id string, h int64) {
	m := f.modelReg.models[id]
	m.RevokedHeight = h
	f.modelReg.put(m)
}

// g8Optimistic switches to the mainnet's settlement: optimistic, the whole miner part held (mainnet table).
func g8Optimistic(t *testing.T, f *fixture, ctx sdk.Context) {
	t.Helper()
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.VerificationMode, p.HoldBps, p.AuditSampleBps = 1, 10000, 2000
	require.NoError(t, f.keeper.Params.Set(ctx, p))
}

// g8Expire drives the shipped EndBlocker at the appointment `due` and at g8Retries retries after it.
func g8Expire(t *testing.T, f *fixture, ctx sdk.Context, due int64) {
	t.Helper()
	require.Greater(t, due, ctx.BlockHeight())
	for i := int64(0); i <= g8Retries; i++ {
		require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(due+i*1000)))
	}
}

func g8Pending(t *testing.T, f *fixture, ctx sdk.Context, jobId string) []int64 {
	t.Helper()
	var out []int64
	require.NoError(t, f.keeper.PendingJobExpiry.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		if key.K2() == jobId {
			out = append(out, key.K1())
		}
		return false, nil
	}))
	return out
}

// g8Stakes is the bond of each staked miner of the fixture, by miner id.
func g8Stakes(t *testing.T, f *fixture, ops map[string]string) map[string]uint64 {
	t.Helper()
	out := map[string]uint64{}
	for mid := range ops {
		m, err := f.keeper.Miner.Get(f.ctx, mid)
		require.NoError(t, err)
		out[mid] = m.Stake
	}
	return out
}

// g8Coverage is what the open jobs still charge to each miner's coverage (stake.go::openJobFees).
func g8Coverage(t *testing.T, f *fixture, ctx sdk.Context) map[string]uint64 {
	t.Helper()
	fees, err := f.keeper.OpenJobFeesForTest(ctx, "")
	require.NoError(t, err)
	return fees
}

// g8Refunded asserts the end of a job that could no longer settle: refunded in full, no appointment left,
// nothing left in the module, no operator paid or slashed, and the coverage of its committee released.
func g8Refunded(t *testing.T, f *fixture, ctx sdk.Context, jobId string, clientAcc sdk.AccAddress, clientBefore int64,
	ops map[string]string, opsBefore map[string]int64, stakesBefore map[string]uint64) {
	t.Helper()
	job, err := f.keeper.Job.Get(ctx, jobId)
	require.NoError(t, err)
	require.Contains(t, job.State, "+expired+refunded")
	require.Empty(t, g8Pending(t, f, ctx, jobId), "no appointment left")
	require.Equal(t, clientBefore, f.bank.balOf(clientAcc).AmountOf("udndr").Int64(), "the client is refunded in full")
	require.True(t, f.bank.mod[types.ModuleName].AmountOf("udndr").IsZero(), "nothing of the fee stays in the module")
	require.Equal(t, opsBefore, g8Balances(t, f, ops), "no operator is paid")
	require.Equal(t, stakesBefore, g8Stakes(t, f, ops), "no operator is slashed")
	require.Empty(t, f.emission.paid)
	for mid, owed := range g8Coverage(t, f, ctx) {
		require.Zero(t, owed, "the refunded job no longer charges the coverage of %s", mid)
	}
}

// RA1 of the review, redundant mode (the default): one member commits before the revocation, the other two
// are refused after it. The committee can never complete, and the semantic settlement of mode 0 is retired
// (G154): refunded at the expiry.
func TestG8RedundantRevocationAfterOneCommitRefunds(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8a1", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	members := g8Committee(t, f, ctx, "g8a1", ops)
	require.Len(t, members, 3)
	text, cfg := testModelSha(omText), testConfigHash(omText)
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[members[0]], "g8a1__"+members[0], omText, text, cfg))
	require.NoError(t, err)
	g8Revoke(f, omText, 12)
	after := ctx.WithBlockHeight(13)
	for _, mid := range members[1:] {
		_, err := srv.CreateCommit(after, g8Vec(ops[mid], "g8a1__"+mid, omText, text, cfg))
		require.ErrorContains(t, err, g8Revoked)
	}
	_, err = srv.SettleSemantic(after, &types.MsgSettleSemantic{Creator: client, JobId: "g8a1"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "redundant semantic settlement is retired")
	_, err = srv.Payout(after, &types.MsgPayout{Creator: client, JobId: "g8a1"})
	require.ErrorContains(t, err, "incomplete committee")
	require.Equal(t, uint64(500), g8Coverage(t, f, ctx)[members[0]], "premise: the open job charges the coverage")

	g8Expire(t, f, ctx, g8Due(t, f, ctx, "g8a1"))
	g8Refunded(t, f, ctx, "g8a1", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
	require.True(t, g8Stored(t, f, ctx, "g8a1__"+members[0]), "the commit stays stored, unpaid")
}

// RA3 of the review, optimistic mode (the mainnet's): seat 2 commits before the revocation, the primary is
// refused after it. Only the primary's commit can settle: refunded at the expiry.
func TestG8OptimisticSecondSeatThenRevocationRefunds(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8a3", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	g8Optimistic(t, f, ctx)
	members := g8Committee(t, f, ctx, "g8a3", ops)
	require.Len(t, members, 3)
	prim, second := members[0], members[1]
	text, cfg := testModelSha(omText), testConfigHash(omText)
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[second], "g8a3__"+second, omText, text, cfg))
	require.NoError(t, err, "the chain accepts a commit from seat 2")
	g8Revoke(f, omText, 12)
	after := ctx.WithBlockHeight(13)
	_, err = srv.CreateCommit(after, g8Vec(ops[prim], "g8a3__"+prim, omText, text, cfg))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	require.ErrorContains(t, err, g8Revoked)
	_, err = srv.SettleSemantic(after, &types.MsgSettleSemantic{Creator: client, JobId: "g8a3"})
	require.ErrorContains(t, err, "primary commit missing")
	require.Equal(t, uint64(500), g8Coverage(t, f, ctx)[prim], "premise: the open job charges the primary's coverage")

	g8Expire(t, f, ctx, g8Due(t, f, ctx, "g8a3"))
	g8Refunded(t, f, ctx, "g8a3", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
}

// Optimistic mode, no revocation: seat 2 commits and the primary never does. The optimistic settlement
// cannot pay seat 2, so seat 2's commit is not service: refunded at the expiry, like a job nobody served.
func TestG8OptimisticSecondSeatAloneRefunds(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8s2", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	g8Optimistic(t, f, ctx)
	members := g8Committee(t, f, ctx, "g8s2", ops)
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[members[1]], "g8s2__"+members[1], omText, testModelSha(omText), testConfigHash(omText)))
	require.NoError(t, err)
	g8Expire(t, f, ctx, g8Due(t, f, ctx, "g8s2"))
	g8Refunded(t, f, ctx, "g8s2", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
}

// Optimistic mode: a primary commit the settlement cannot read ("primary commit invalid") can never be
// replaced (commits are immutable), so the job can never settle: refunded at the expiry. Since G154
// CreateCommit refuses such a commit (types/commit_result.go::ValidateCommitResult); the store still holds the
// ones a chain accepted before, which this case writes directly.
func TestG8OptimisticUnreadablePrimaryCommitRefunds(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8iv", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	g8Optimistic(t, f, ctx)
	prim := g8Committee(t, f, ctx, "g8iv", ops)[0]
	key := "g8iv__" + prim
	bad := g8Vec(ops[prim], key, omText, testModelSha(omText), testConfigHash(omText))
	bad.ResultCommit = "not a vector"
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), bad)
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "result_commit of a primary commit is the embedding hash")
	require.False(t, g8Stored(t, f, ctx, key), "a refused commit is not stored")
	require.NoError(t, f.keeper.Commit.Set(ctx, key, types.Commit{JobId: key, Creator: ops[prim], ResultCommit: bad.ResultCommit,
		AnswerHash: bad.AnswerHash, ModelId: bad.ModelId, WeightsHash: bad.WeightsHash, Kind: bad.Kind, PromptCommit: bad.PromptCommit}))
	_, err = srv.SettleSemantic(ctx.WithBlockHeight(12), &types.MsgSettleSemantic{Creator: client, JobId: "g8iv"})
	require.ErrorContains(t, err, "primary commit invalid")
	g8Expire(t, f, ctx, g8Due(t, f, ctx, "g8iv"))
	g8Refunded(t, f, ctx, "g8iv", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
}

// RA3b of the review, the witness: seat 2 commits, the primary is first refused (no config_hash), then
// commits: the job settles. Nothing here may change.
func TestG8OptimisticSecondSeatThenPrimarySettles(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8w", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	g8Optimistic(t, f, ctx)
	members := g8Committee(t, f, ctx, "g8w", ops)
	prim, second := members[0], members[1]
	text, cfg := testModelSha(omText), testConfigHash(omText)
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[second], "g8w__"+second, omText, text, cfg))
	require.NoError(t, err)
	_, err = srv.CreateCommit(ctx.WithBlockHeight(12), g8Vec(ops[prim], "g8w__"+prim, omText, text, ""))
	require.ErrorContains(t, err, "config_hash required")
	_, err = srv.SettleSemantic(ctx.WithBlockHeight(13), &types.MsgSettleSemantic{Creator: client, JobId: "g8w"})
	require.ErrorContains(t, err, "primary commit missing")
	_, err = srv.CreateCommit(ctx.WithBlockHeight(14), g8Vec(ops[prim], "g8w__"+prim, omText, text, cfg))
	require.NoError(t, err)
	_, err = srv.SettleSemantic(ctx.WithBlockHeight(15), &types.MsgSettleSemantic{Creator: client, JobId: "g8w"})
	require.NoError(t, err)
	g8Expire(t, f, ctx, g8Due(t, f, ctx, "g8w"))
	job, err := f.keeper.Job.Get(ctx, "g8w")
	require.NoError(t, err)
	require.Contains(t, job.State, "+paid+optimistic")
	require.NotContains(t, job.State, "expired")
}

// Optimistic mode: the primary commits before the revocation and nobody settles before the expiry. The
// job can still settle (settleOptimistic reads no revocation): the expiry reschedules it, never refunds it,
// and the settlement after the expiry pays normally.
func TestG8OptimisticPrimaryCommitIsNeverRefunded(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8p", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	g8Optimistic(t, f, ctx)
	prim := g8Committee(t, f, ctx, "g8p", ops)[0]
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[prim], "g8p__"+prim, omText, testModelSha(omText), testConfigHash(omText)))
	require.NoError(t, err)
	g8Revoke(f, omText, 12)
	due := g8Due(t, f, ctx, "g8p")
	g8Expire(t, f, ctx, due)
	job, err := f.keeper.Job.Get(ctx, "g8p")
	require.NoError(t, err)
	require.Equal(t, "open", job.State, "not refunded")
	require.NotEmpty(t, g8Pending(t, f, ctx, "g8p"), "rescheduled")
	require.Equal(t, clientBefore-500, f.bank.balOf(clientAcc).AmountOf("udndr").Int64())
	_, err = srv.SettleSemantic(ctx.WithBlockHeight(due+g8Retries*1000+1), &types.MsgSettleSemantic{Creator: client, JobId: "g8p"})
	require.NoError(t, err)
	job, err = f.keeper.Job.Get(ctx, "g8p")
	require.NoError(t, err)
	require.Contains(t, job.State, "+paid+optimistic")
}

func g8Armed(t *testing.T, f *fixture, ctx sdk.Context, on bool) {
	t.Helper()
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.EnforceModelRegistry = on
	require.NoError(t, f.keeper.Params.Set(ctx, p))
}

// Redundant mode: a job opened while the registry was not enforced names no model, and once the registry is
// enforced it takes no answer ("cannot be served now"). One member answered before: the committee can never
// complete, so the job is refunded at the expiry, as after a revocation.
func TestG8RedundantJobWithoutModelUnderAnArmedRegistryRefunds(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	g8Armed(t, f, ctx, false)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8nm", Fee: 500})
	require.NoError(t, err)
	members := g8Committee(t, f, ctx, "g8nm", ops)
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[members[0]], "g8nm__"+members[0], "", "", ""))
	require.NoError(t, err, "while the registry is off any answer is accepted")
	g8Armed(t, f, ctx, true)
	for _, mid := range members[1:] {
		_, err := srv.CreateCommit(ctx.WithBlockHeight(12), g8Vec(ops[mid], "g8nm__"+mid, omText, testModelSha(omText), testConfigHash(omText)))
		require.ErrorContains(t, err, "names no model and cannot be served now")
	}
	g8Expire(t, f, ctx, g8Due(t, f, ctx, "g8nm"))
	g8Refunded(t, f, ctx, "g8nm", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
}

// Redundant mode: the model is revoked after one answer, then the registry is no longer enforced. Answers are
// accepted again, but the committee is still incomplete at the job's expiry: refunded like any incomplete
// committee (G8 s6, g8_s6_expiry_test.go), and the late committee settles nothing. Before s6 the expiry
// rescheduled it while answers were accepted, and an incomplete committee on a live model waited for ever
// (g8_s6_expiry_test.go::TestG8S6_AnIncompleteCommitteeOnALiveModelIsRefundedAtItsExpiry).
func TestG8RedundantRevokedModelUnderADisarmedRegistryRefunds(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8dr", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	members := g8Committee(t, f, ctx, "g8dr", ops)
	text, cfg := testModelSha(omText), testConfigHash(omText)
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[members[0]], "g8dr__"+members[0], omText, text, cfg))
	require.NoError(t, err)
	g8Revoke(f, omText, 12)
	g8Armed(t, f, ctx, false)
	due := g8Due(t, f, ctx, "g8dr")
	g8Expire(t, f, ctx, due)
	g8Refunded(t, f, ctx, "g8dr", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
	late := ctx.WithBlockHeight(due + g8Retries*1000 + 1)
	for _, mid := range members[1:] {
		_, err := srv.CreateCommit(late, g8Vec(ops[mid], "g8dr__"+mid, omText, text, cfg))
		require.NoError(t, err, "answers are accepted again")
	}
	_, err = srv.SettleSemantic(late, &types.MsgSettleSemantic{Creator: client, JobId: "g8dr"})
	require.ErrorContains(t, err, "escrow already returned")
	g8Refunded(t, f, late, "g8dr", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
}
