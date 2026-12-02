package keeper_test

import (
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// commitFixture enforces the registry, registers the job's three models plus a second text model and a
// second judge, and stores job "cj" frozen at height 9 on the first three. It returns a context at
// height 20, the server and the operator of miner m0.
func commitFixture(t *testing.T) (*fixture, sdk.Context, types.MsgServer, string) {
	t.Helper()
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(20)
	op, err := f.addressCodec.BytesToString([]byte("minerOperator_______________"))
	require.NoError(t, err)
	require.NoError(t, gvSetMiner(f, ctx, "m0", types.Miner{MinerId: "m0", Operator: op}))
	p := keeper.RedundantTestParams()
	p.EnforceModelRegistry = true
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	for _, m := range []mrtypes.Model{
		testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT),
		testModel("other-text", mrtypes.ModelKind_MODEL_KIND_TEXT),
		testModel(omJudge, mrtypes.ModelKind_MODEL_KIND_JUDGE),
		testModel(omEmbed, mrtypes.ModelKind_MODEL_KIND_EMBEDDING),
	} {
		f.modelReg.put(m)
	}
	newJudge := testModel("judge-v2", mrtypes.ModelKind_MODEL_KIND_JUDGE)
	newJudge.ActivateHeight = 15 // in force after the job's anchor
	f.modelReg.put(newJudge)
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(ctx, "cj", 9))
	require.NoError(t, f.keeper.Job.Set(ctx, "cj", types.Job{JobId: "cj", State: "open",
		ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed}))
	return f, ctx, srv, op
}

// commitOn is a commit on `model` with the weights digest `hash` and the config_hash of the test model
// of that id (testConfigHash), so a case whose subject is the model or the weights is not refused on the
// configuration first, nor on the result (registryResultFor).
func commitOn(op, key, model, hash string) *types.MsgCreateCommit {
	return &types.MsgCreateCommit{Creator: op, JobId: key, PromptCommit: "p", ResultCommit: registryResultFor(key), Kind: "semantic",
		ModelId: model, WeightsHash: hash, ConfigHash: testConfigHash(model), AnswerHash: fixtureAnswerHash(key)}
}

// registryResultFor is a result_commit of the form the genre of `key` requires
// (types/commit_result.go::ValidateCommitResult), which CreateCommit checks before the model: the embedding hash on
// a primary commit, a vote on a redo verdict, a free byte string on any other key.
func registryResultFor(key string) string {
	if p, ok := types.ParseCommitKey(key); ok && p.Kind == types.CommitKeyRedoVerdict {
		return types.RedoVerdictValid
	}
	return fixtureResultFor(key, "r")
}

// An answer names the job's model, never another active one. The re-inference that named it too
// (`<job>__redo__<m>`) is retired since G154 and refused on its key (TestG154RedoReCommitIsRefused).
func TestCommitMustNameTheJobModel(t *testing.T) {
	_, ctx, srv, op := commitFixture(t)
	_, err := srv.CreateCommit(ctx, commitOn(op, "cj__m0", "other-text", testModelSha("other-text")))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "another active text model is not the job's")
	_, err = srv.CreateCommit(ctx, commitOn(op, "cj__m0", "other-text", testModelSha(omText)))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the job's weights under another model's name: the declaration is false")
	_, err = srv.CreateCommit(ctx, commitOn(op, "cj__m0", omText, testModelSha(omText)))
	require.NoError(t, err)
}

// A verdict names the judge frozen on the job, not the judge in force when it is written.
func TestVerdictMustNameTheJobJudge(t *testing.T) {
	_, ctx, srv, op := commitFixture(t)
	_, err := srv.CreateCommit(ctx, commitOn(op, "cj__verdict__m0", "judge-v2", testModelSha("judge-v2")))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the judge in force now is not the job's judge")
	_, err = srv.CreateCommit(ctx, commitOn(op, "cj__verdict__m0", omText, testModelSha(omText)))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "a verdict is not written by the work model")
	_, err = srv.CreateCommit(ctx, commitOn(op, "cj__verdict__m0", omJudge, testModelSha(omJudge)))
	require.NoError(t, err)
	_, err = srv.CreateCommit(ctx, commitOn(op, "cj__redo__verdict__m0", "judge-v2", testModelSha("judge-v2")))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
	_, err = srv.CreateCommit(ctx, commitOn(op, "cj__redo__verdict__m0", omJudge, testModelSha(omJudge)))
	require.NoError(t, err)
}

// The weights hash is the sha256 of one of the model's weights or adapter artifacts, case ignored.
func TestCommitWeightsMatchAnArtifact(t *testing.T) {
	f, ctx, srv, op := commitFixture(t)
	for _, j := range []string{"j1", "j2", "j3", "j4"} {
		require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(ctx, j, 9))
		require.NoError(t, f.keeper.Job.Set(ctx, j, types.Job{JobId: j, ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed}))
	}
	_, err := srv.CreateCommit(ctx, commitOn(op, "j1__m0", "", testModelSha(omText)))
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "model_id missing")
	_, err = srv.CreateCommit(ctx, commitOn(op, "j2__m0", omText, ""))
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "weights_hash missing")
	_, err = srv.CreateCommit(ctx, commitOn(op, "j3__m0", omText, testModelSha("other-text")))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the weights of another model")
	upper := strings.ToUpper(testModelSha(omText))
	_, err = srv.CreateCommit(ctx, commitOn(op, "j4__m0", omText, upper))
	require.NoError(t, err)
	got, err := f.keeper.Commit.Get(ctx, "j4__m0")
	require.NoError(t, err)
	require.Equal(t, omText, got.ModelId)
	require.Equal(t, upper, got.WeightsHash)
}

// A job opened before its model's sunset is still served after it; a revocation stops it.
func TestJobOpenedBeforeSunsetCommitsAfterIt(t *testing.T) {
	f, ctx, srv, op := commitFixture(t)
	m := f.modelReg.models[omText]
	m.SunsetHeight = 12 // after the anchor at 9, before the commit at 20
	f.modelReg.put(m)
	_, err := srv.CreateCommit(ctx, commitOn(op, "cj__m0", omText, testModelSha(omText)))
	require.NoError(t, err, "the sunset never reaches a job already open")

	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(ctx, "cj2", 9))
	require.NoError(t, f.keeper.Job.Set(ctx, "cj2", types.Job{JobId: "cj2", ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed}))
	m.RevokedHeight = 18
	f.modelReg.put(m)
	_, err = srv.CreateCommit(ctx, commitOn(op, "cj2__m0", omText, testModelSha(omText)))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "a revocation reaches the jobs in flight")
	// The registry returns no record for a revoked model, so the weights check would refuse too: the
	// reason pins the refusal on the revocation itself.
	require.ErrorContains(t, err, "can no longer serve this job (revoked)")
}

// A job opened while the registry was not enforced names no model and is not served once it is.
func TestJobWithoutModelNotServedWhenArmed(t *testing.T) {
	f, ctx, srv, op := commitFixture(t)
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(ctx, "old", 9))
	require.NoError(t, f.keeper.Job.Set(ctx, "old", types.Job{JobId: "old"}))
	_, err := srv.CreateCommit(ctx, commitOn(op, "old__m0", omText, testModelSha(omText)))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
}

// An epoch marker names no job: its model is a judge model active at the current height.
func TestEpochMarkerNamesAnActiveJudge(t *testing.T) {
	_, ctx, srv, op := commitFixture(t)
	_, err := srv.CreateCommit(ctx, commitOn(op, "e3__reveals__m0", omText, testModelSha(omText)))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "a text model does not write an epoch marker")
	_, err = srv.CreateCommit(ctx, commitOn(op, "e3__reveals__m0", "judge-v2", testModelSha("judge-v2")))
	require.NoError(t, err)
}

// Parameter off (the default): no model check, so a devnet without registered models still works.
func TestCreateCommitNoEnforceByDefault(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	op, err := f.addressCodec.BytesToString([]byte("minerOperator_______________"))
	require.NoError(t, err)
	require.NoError(t, gvSetMiner(f, f.ctx, "m0", types.Miner{MinerId: "m0", Operator: op}))
	require.NoError(t, f.keeper.Job.Set(f.ctx, "job1", types.Job{JobId: "job1"}))
	_, err = srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: op, JobId: "job1__m0", ResultCommit: embeddingHashOf("r"), Kind: "semantic", AnswerHash: testAnswerHash})
	require.NoError(t, err)
}
