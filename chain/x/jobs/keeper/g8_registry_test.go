package keeper_test

import (
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8: only the registered models serve, from genesis on. The benches below drive the shipped messages
// and the shipped EndBlocker: an opening on a model that cannot serve takes no deposit, a commit whose
// compute configuration is not the registered one is refused with its reason, and the refusals end in
// a full refund to the client with no miner paid.

const (
	g8NoConfig  = "config_hash required (model registry enforced)"
	g8BadConfig = "config_hash does not match the compute configuration registered for this model_id"
	g8Revoked   = "can no longer serve this job (revoked)"
)

// g8Fixture is armedRegistry (one text model at a minimum fee of 500, one judge, one embedder, all
// active from height 1, the context at height 10) over the zero-stake filler pool and three staked miners
// that serve the three models. It returns the operator of each staked miner, by miner id: the filler
// never wins a seat, so the work committee is drawn among these three.
func g8Fixture(t *testing.T) (*fixture, sdk.Context, types.MsgServer, string, map[string]string) {
	t.Helper()
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	ops := map[string]string{}
	for i, name := range []string{"g8-operator-a", "g8-operator-b", "g8-operator-c"} {
		m := registeredMiner(t, byte(0x51+0x10*i), 1_000_000)
		m.Operator = ssAddr20(t, f, name)
		require.NoError(t, gvSetMiner(f, f.ctx, m.MinerId, m))
		ops[m.MinerId] = m.Operator
	}
	ctx, srv, client := armedRegistry(t, f)
	return f, ctx, srv, client, ops
}

func g8Acc(t *testing.T, f *fixture, addr string) sdk.AccAddress {
	t.Helper()
	bz, err := f.addressCodec.StringToBytes(addr)
	require.NoError(t, err)
	return sdk.AccAddress(bz)
}

// g8Committee is the work committee of job `jobId`, each member with its operator.
func g8Committee(t *testing.T, f *fixture, ctx sdk.Context, jobId string, ops map[string]string) []string {
	t.Helper()
	members, err := f.keeper.AssignedCommitteeOrderedForTest(ctx, jobId, keeper.CommitteeSize)
	require.NoError(t, err)
	require.NotEmpty(t, members, "the job has a work committee")
	for _, mid := range members {
		require.Contains(t, ops, mid, "the committee is drawn among the staked miners")
	}
	return members
}

// g8Due is the height of the expiry appointment of job `jobId`, read back from the store.
func g8Due(t *testing.T, f *fixture, ctx sdk.Context, jobId string) int64 {
	t.Helper()
	due := int64(-1)
	require.NoError(t, f.keeper.PendingJobExpiry.Walk(ctx, nil, func(key collections.Pair[int64, string]) (bool, error) {
		if key.K2() == jobId {
			due = key.K1()
			return true, nil
		}
		return false, nil
	}))
	return due
}

// g8Balances is the udndr balance of each operator.
func g8Balances(t *testing.T, f *fixture, ops map[string]string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, op := range ops {
		out[op] = f.bank.balOf(g8Acc(t, f, op)).AmountOf("udndr").Int64()
	}
	return out
}

func g8Commit(op, key, model, weights, config string) *types.MsgCreateCommit {
	return &types.MsgCreateCommit{Creator: op, JobId: key, PromptCommit: "p", ResultCommit: registryResultFor(key), Kind: "semantic",
		ModelId: model, WeightsHash: weights, ConfigHash: config, AnswerHash: fixtureAnswerHash(key)}
}

func g8Stored(t *testing.T, f *fixture, ctx sdk.Context, key string) bool {
	t.Helper()
	has, err := f.keeper.Commit.Has(ctx, key)
	require.NoError(t, err)
	return has
}

// (a) An opening on a model that cannot serve is refused with its reason before the escrow is taken:
// the client's balance, the module's balance, the job and its expiry appointment are all untouched.
func TestG8OpeningRefusedTakesNoDeposit(t *testing.T) {
	cases := map[string]struct {
		model string
		setup func(f *fixture)
	}{
		"a model that is not registered": {model: "ghost"},
		"a model revoked in the block of the opening": {model: omText, setup: func(f *fixture) {
			m := f.modelReg.models[omText]
			m.RevokedHeight = 10 // after the anchor at 9: activity at the anchor is not enough
			f.modelReg.put(m)
		}},
		"a model whose end is the anchor": {model: omText, setup: func(f *fixture) {
			m := f.modelReg.models[omText]
			m.SunsetHeight = 9
			f.modelReg.put(m)
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f, ctx, srv, client, _ := g8Fixture(t)
			if tc.setup != nil {
				tc.setup(f)
			}
			clientAcc := g8Acc(t, f, client)
			before := f.bank.balOf(clientAcc)
			moduleBefore := f.bank.mod[types.ModuleName]
			_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8a", Fee: 500, ModelId: tc.model})
			require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
			require.ErrorContains(t, err, "is not active at the job's anchor height 9")
			require.Equal(t, before, f.bank.balOf(clientAcc), "no deposit is taken")
			require.Equal(t, moduleBefore, f.bank.mod[types.ModuleName], "nothing reaches the module")
			has, herr := f.keeper.Job.Has(ctx, "g8a")
			require.NoError(t, herr)
			require.False(t, has)
			require.Equal(t, int64(-1), g8Due(t, f, ctx, "g8a"), "no expiry appointment without an escrow")
		})
	}
}

// (b) The compute configuration is checked on every genre of key, against the model the genre names:
// an answer against the job's model, a verdict and a redo verdict against the job's judge, an epoch
// marker against the judge it names. Absent: refused; another model's digest: refused. The re-inference
// (`<job>__redo__<m>`) is retired since G154 and refused on its key before any model check
// (TestG154RedoReCommitIsRefused).
func TestG8CommitChecksTheComputeConfiguration(t *testing.T) {
	f, ctx, srv, op := commitFixture(t)
	require.NotEqual(t, testConfigHash(omText), testConfigHash(omJudge), "premise: the model and the judge differ in configuration")
	require.NotEqual(t, testConfigHash(omJudge), testConfigHash("judge-v2"), "premise: the two judges differ in configuration")
	for _, j := range []string{"cb1", "cb3", "cb4"} {
		require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(ctx, j, 9))
		require.NoError(t, f.keeper.Job.Set(ctx, j, types.Job{JobId: j, State: "open", ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed}))
	}
	text, judge := testModelSha(omText), testModelSha(omJudge)
	refusals := []struct {
		name string
		msg  *types.MsgCreateCommit
		is   error
		want string
	}{
		{"an answer without config_hash", g8Commit(op, "cb1__m0", omText, text, ""), sdkerrors.ErrInvalidRequest, g8NoConfig},
		{"an answer with a blank config_hash", g8Commit(op, "cb1__m0", omText, text, "   "), sdkerrors.ErrInvalidRequest, g8NoConfig},
		{"an answer with the judge's configuration", g8Commit(op, "cb1__m0", omText, text, testConfigHash(omJudge)), sdkerrors.ErrUnauthorized, g8BadConfig},
		{"an answer with the digest in upper case", g8Commit(op, "cb1__m0", omText, text, strings.ToUpper(testConfigHash(omText))),
			sdkerrors.ErrUnauthorized, g8BadConfig},
		{"a verdict without config_hash", g8Commit(op, "cb3__verdict__m0", omJudge, judge, ""), sdkerrors.ErrInvalidRequest, g8NoConfig},
		{"a verdict with the configuration of the work model", g8Commit(op, "cb3__verdict__m0", omJudge, judge, testConfigHash(omText)),
			sdkerrors.ErrUnauthorized, g8BadConfig},
		{"a re-verdict with the configuration of the work model", g8Commit(op, "cb4__redo__verdict__m0", omJudge, judge, testConfigHash(omText)),
			sdkerrors.ErrUnauthorized, g8BadConfig},
		{"an epoch marker without config_hash", g8Commit(op, "e3__reveals__m0", "judge-v2", testModelSha("judge-v2"), ""),
			sdkerrors.ErrInvalidRequest, g8NoConfig},
		{"an epoch marker with another judge's configuration", g8Commit(op, "e3__reveals__m0", "judge-v2", testModelSha("judge-v2"), testConfigHash(omJudge)),
			sdkerrors.ErrUnauthorized, g8BadConfig},
	}
	for _, tc := range refusals {
		_, err := srv.CreateCommit(ctx, tc.msg)
		require.ErrorIs(t, err, tc.is, tc.name)
		require.ErrorContains(t, err, tc.want, tc.name)
		require.False(t, g8Stored(t, f, ctx, tc.msg.JobId), "%s: a refused commit is not stored", tc.name)
	}

	// The same keys with the configuration of the model their genre names are accepted.
	for _, msg := range []*types.MsgCreateCommit{
		g8Commit(op, "cb1__m0", omText, text, testConfigHash(omText)),
		g8Commit(op, "cb3__verdict__m0", omJudge, judge, testConfigHash(omJudge)),
		g8Commit(op, "cb4__redo__verdict__m0", omJudge, judge, testConfigHash(omJudge)),
		g8Commit(op, "e3__reveals__m0", "judge-v2", testModelSha("judge-v2"), testConfigHash("judge-v2")),
	} {
		_, err := srv.CreateCommit(ctx, msg)
		require.NoError(t, err, msg.JobId)
		require.True(t, g8Stored(t, f, ctx, msg.JobId), msg.JobId)
	}
}

// (b) Registry not enforced: config_hash is ignored, like weights_hash.
func TestG8ConfigHashIgnoredWhileDisarmed(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	op, err := f.addressCodec.BytesToString([]byte("minerOperator_______________"))
	require.NoError(t, err)
	require.NoError(t, gvSetMiner(f, f.ctx, "m0", types.Miner{MinerId: "m0", Operator: op}))
	require.NoError(t, f.keeper.Job.Set(f.ctx, "job1", types.Job{JobId: "job1"}))
	require.NoError(t, f.keeper.Job.Set(f.ctx, "job2", types.Job{JobId: "job2"}))
	_, err = srv.CreateCommit(f.ctx, g8Commit(op, "job1__m0", "", "", ""))
	require.NoError(t, err)
	_, err = srv.CreateCommit(f.ctx, g8Commit(op, "job2__m0", "", "", "not a digest"))
	require.NoError(t, err)
}

// (c) The commits of the whole committee are refused on their configuration: nobody served the job, it
// expires at its appointment, the client gets its whole fee back, and no operator is paid anything.
func TestG8RefusedCommitsPayNoMinerAndRefundTheClient(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	opsBefore := g8Balances(t, f, ops)
	const fee = 500
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "g8c", Fee: fee, ModelId: omText})
	require.NoError(t, err)
	require.Equal(t, clientBefore-fee, f.bank.balOf(clientAcc).AmountOf("udndr").Int64(), "the escrow is taken")

	text := testModelSha(omText)
	for _, mid := range g8Committee(t, f, ctx, "g8c", ops) {
		key := "g8c__" + mid
		_, err := srv.CreateCommit(ctx, g8Commit(ops[mid], key, omText, text, testConfigHash(omJudge)))
		require.ErrorContains(t, err, g8BadConfig, mid)
		_, err = srv.CreateCommit(ctx, g8Commit(ops[mid], key, omText, text, ""))
		require.ErrorContains(t, err, g8NoConfig, mid)
		require.False(t, g8Stored(t, f, ctx, key))
	}

	due := g8Due(t, f, ctx, "g8c")
	require.Greater(t, due, ctx.BlockHeight(), "the opening booked its expiry")
	require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(due)))
	job, err := f.keeper.Job.Get(ctx, "g8c")
	require.NoError(t, err)
	require.Contains(t, job.State, "+expired+refunded")
	require.Equal(t, clientBefore, f.bank.balOf(clientAcc).AmountOf("udndr").Int64(), "the client is refunded in full")
	require.True(t, f.bank.mod[types.ModuleName].AmountOf("udndr").IsZero(), "the module keeps nothing of the fee")
	require.Equal(t, opsBefore, g8Balances(t, f, ops), "no operator is paid")
	require.Empty(t, f.emission.paid, "no work pay either")
}

// (d) A revocation, in optimistic mode (the mainnet's): no opening and no commit from its height. A job
// whose primary answered before it still settles after it; a job whose primary did not can never settle,
// so it is refunded in full at its expiry, like a job nobody served, and the member that committed on it
// is neither paid nor slashed. The commit it anchored stays stored as it was. The redundant mode settles
// nothing since G154 (job_expiry.go::canStillSettle), so it has no settleable twin to show here.
func TestG8RevokedModelStopsOpeningsAndCommits(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	const fee = 500
	for _, j := range []string{"g8served", "g8idle", "g8complete"} {
		_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: j, Fee: fee, ModelId: omText})
		require.NoError(t, err, j)
	}
	g8Optimistic(t, f, ctx)
	text, cfg := testModelSha(omText), testConfigHash(omText)
	served := g8Committee(t, f, ctx, "g8served", ops)
	require.GreaterOrEqual(t, len(served), 2, "premise: seat 2 commits before the revocation, the primary after")
	acquired := "g8served__" + served[1]
	_, err := srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[served[1]], acquired, omText, text, cfg))
	require.NoError(t, err, "before the revocation the commit is accepted")
	stored, err := f.keeper.Commit.Get(ctx, acquired)
	require.NoError(t, err)
	complete := g8Committee(t, f, ctx, "g8complete", ops)
	_, err = srv.CreateCommit(ctx.WithBlockHeight(11), g8Vec(ops[complete[0]], "g8complete__"+complete[0], omText, text, cfg))
	require.NoError(t, err, "the primary of g8complete answers before the revocation")

	g8Revoke(f, omText, 12)
	after := ctx.WithBlockHeight(13)

	// No commit from the revocation on, whatever its configuration.
	for _, mid := range append([]string{served[0]}, served[2:]...) {
		_, err := srv.CreateCommit(after, g8Vec(ops[mid], "g8served__"+mid, omText, text, cfg))
		require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
		require.ErrorContains(t, err, g8Revoked)
	}
	for _, mid := range g8Committee(t, f, ctx, "g8idle", ops) {
		_, err := srv.CreateCommit(after, g8Vec(ops[mid], "g8idle__"+mid, omText, text, cfg))
		require.ErrorContains(t, err, g8Revoked)
		require.False(t, g8Stored(t, f, ctx, "g8idle__"+mid))
	}
	_, err = srv.SettleSemantic(after, &types.MsgSettleSemantic{Creator: client, JobId: "g8served"})
	require.ErrorContains(t, err, "primary commit missing", "the primary of g8served can no longer answer")

	// No opening either: the escrow is not taken.
	beforeLate := f.bank.balOf(clientAcc)
	_, err = srv.OpenJob(after, &types.MsgOpenJob{Creator: client, JobId: "g8late", Fee: fee, ModelId: omText})
	require.ErrorContains(t, err, "is not active at the job's anchor height 12")
	require.Equal(t, beforeLate, f.bank.balOf(clientAcc), "a refused opening takes no deposit")

	// The expiry: the two jobs that can no longer settle are refunded in full; the complete one is not.
	due := g8Due(t, f, ctx, "g8idle")
	require.Equal(t, due, g8Due(t, f, ctx, "g8served"), "the jobs were opened in the same block")
	g8Expire(t, f, ctx, due)
	for _, j := range []string{"g8idle", "g8served"} {
		job, err := f.keeper.Job.Get(ctx, j)
		require.NoError(t, err)
		require.Contains(t, job.State, "+expired+refunded", j)
		require.Empty(t, g8Pending(t, f, ctx, j), "%s: no appointment left", j)
	}
	completeJob, err := f.keeper.Job.Get(ctx, "g8complete")
	require.NoError(t, err)
	require.NotContains(t, completeJob.State, "expired", "a primary that answered before the revocation is not refunded")
	require.Equal(t, clientBefore-fee, f.bank.balOf(clientAcc).AmountOf("udndr").Int64(), "two fees back, the settleable one held")
	require.Equal(t, int64(fee), f.bank.mod[types.ModuleName].AmountOf("udndr").Int64())
	require.Equal(t, opsBefore, g8Balances(t, f, ops), "no operator is paid by an expiry")
	require.Equal(t, stakesBefore, g8Stakes(t, f, ops), "no operator is slashed by it")
	again, err := f.keeper.Commit.Get(ctx, acquired)
	require.NoError(t, err)
	require.Equal(t, stored, again, "the commit accepted before the revocation stays as it was")

	// The job whose primary answered settles after the revocation and after the expiry pass.
	_, err = srv.SettleSemantic(ctx.WithBlockHeight(due+g8Retries*1000+1), &types.MsgSettleSemantic{Creator: client, JobId: "g8complete"})
	require.NoError(t, err, "a commit accepted before the revocation settles normally")
	completeJob, err = f.keeper.Job.Get(ctx, "g8complete")
	require.NoError(t, err)
	require.Contains(t, completeJob.State, "+paid+optimistic")
}

// (e) A dated end: no opening with an anchor at the end, and a job opened before it is still served
// after it, on the configuration registered.
func TestG8SunsetEndsOpeningsNotTheJobsInFlight(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	m := f.modelReg.models[omText]
	m.SunsetHeight = 20
	f.modelReg.put(m)

	_, err := srv.OpenJob(ctx.WithBlockHeight(20), &types.MsgOpenJob{Creator: client, JobId: "g8before", Fee: 500, ModelId: omText})
	require.NoError(t, err, "the anchor at 19 is before the end")

	clientAcc := g8Acc(t, f, client)
	before := f.bank.balOf(clientAcc)
	_, err = srv.OpenJob(ctx.WithBlockHeight(21), &types.MsgOpenJob{Creator: client, JobId: "g8after", Fee: 500, ModelId: omText})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	require.ErrorContains(t, err, "is not active at the job's anchor height 20")
	require.Equal(t, before, f.bank.balOf(clientAcc), "a refused opening takes no deposit")

	late := ctx.WithBlockHeight(30)
	members := g8Committee(t, f, late, "g8before", ops)
	key := "g8before__" + members[0]
	_, err = srv.CreateCommit(late, g8Commit(ops[members[0]], key, omText, testModelSha(omText), testConfigHash(omJudge)))
	require.ErrorContains(t, err, g8BadConfig, "after the end the configuration is still checked")
	_, err = srv.CreateCommit(late, g8Commit(ops[members[0]], key, omText, testModelSha(omText), testConfigHash(omText)))
	require.NoError(t, err, "a job opened before the end commits after it")
	require.True(t, g8Stored(t, f, late, key))
}
