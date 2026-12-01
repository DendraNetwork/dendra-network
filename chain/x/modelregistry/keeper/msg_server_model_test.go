package keeper_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

const (
	testAnnounce   = 100
	testTransition = 50
)

func govAddr(t *testing.T, f *fixture) string {
	s, err := f.addressCodec.BytesToString(authtypes.NewModuleAddress(types.GovModuleName))
	require.NoError(t, err)
	return s
}

func at(f *fixture, h int64) context.Context {
	return sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h)
}

func sha(name string) string {
	s := sha256.Sum256([]byte(name))
	return hex.EncodeToString(s[:])
}

// model is a valid record of `kind` activating at `activate`, whose weights digest is sha(id) and whose
// weights merkle root is sha("merkle:" + id).
func model(id string, kind types.ModelKind, activate int64) types.Model {
	m := types.Model{
		Id: id, Kind: kind, ParamCount: 8_000_000_000, MinMemMb: 8192, ActivateHeight: activate,
		Engines: []string{"ollama-0.34.4"}, License: "apache-2.0",
		Artifacts: []types.Artifact{{
			Path: "model.gguf", Sha256: sha(id), SizeBytes: 4 << 30, HfRepo: "org/model",
			HfRevision: strings.Repeat("a", 40), Role: types.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Format: "gguf",
			MerkleRoot: sha("merkle:" + id),
		}},
		Compute: types.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", ParallelSlots: 4, ContextTokens: 8192},
	}
	if types.IsWorkKind(kind) {
		m.MinJobFeeUdndr, m.PriceOutPerMtokUdndr, m.PriceInPerMtokUdndr = 1000, 2000, 500
	}
	return m
}

// registryFixture sets short delays, so a test reads in heights it can follow.
func registryFixture(t *testing.T) (*fixture, types.MsgServer, string) {
	f := initFixture(t)
	require.NoError(t, f.keeper.Params.Set(f.ctx, types.NewParams(testAnnounce, testTransition)))
	return f, keeper.NewMsgServerImpl(f.keeper), govAddr(t, f)
}

func register(t *testing.T, f *fixture, srv types.MsgServer, auth string, h int64, m types.Model) {
	t.Helper()
	_, err := srv.RegisterModel(at(f, h), &types.MsgRegisterModel{Authority: auth, Model: m})
	require.NoError(t, err)
}

// Every model message is governance only.
func TestModelMessagesAreGovOnly(t *testing.T) {
	f, srv, _ := registryFixture(t)
	bad, err := f.addressCodec.BytesToString([]byte("notTheGovAuthority__________"))
	require.NoError(t, err)
	ctx := at(f, 10)
	_, err = srv.RegisterModel(ctx, &types.MsgRegisterModel{Authority: bad, Model: model("m", types.ModelKind_MODEL_KIND_TEXT, 200)})
	require.ErrorIs(t, err, types.ErrInvalidSigner)
	_, err = srv.DeregisterModel(ctx, &types.MsgDeregisterModel{Authority: bad, Id: "m", SunsetHeight: 1000})
	require.ErrorIs(t, err, types.ErrInvalidSigner)
	_, err = srv.CancelSunset(ctx, &types.MsgCancelSunset{Authority: bad, Id: "m"})
	require.ErrorIs(t, err, types.ErrInvalidSigner)
	_, err = srv.RevokeModel(ctx, &types.MsgRevokeModel{Authority: bad, Id: "m", Reason: "x"})
	require.ErrorIs(t, err, types.ErrInvalidSigner)
	_, err = srv.SetModelPrice(ctx, &types.MsgSetModelPrice{Authority: bad, Id: "m", MinJobFeeUdndr: 1, PriceOutPerMtokUdndr: 1, PriceInPerMtokUdndr: 1})
	require.ErrorIs(t, err, types.ErrInvalidSigner)
}

// An id is never rewritten, whatever its record: a new version is a new id that names its predecessor.
func TestRegisterModelRefusesAnExistingId(t *testing.T) {
	f, srv, auth := registryFixture(t)
	first := model("llama", types.ModelKind_MODEL_KIND_TEXT, 200)
	register(t, f, srv, auth, 10, first)

	again := model("llama", types.ModelKind_MODEL_KIND_TEXT, 300)
	again.Artifacts[0].Sha256 = sha("other weights")
	_, err := srv.RegisterModel(at(f, 20), &types.MsgRegisterModel{Authority: auth, Model: again})
	require.ErrorIs(t, err, types.ErrModelExists)
	got, ok := f.keeper.GetModel(f.ctx, "llama")
	require.True(t, ok)
	require.Equal(t, first.Artifacts, got.Artifacts, "the first record must be untouched")
	require.Equal(t, int64(10), got.RegisteredHeight, "the chain writes the registration height")

	next := model("llama-v2", types.ModelKind_MODEL_KIND_TEXT, 300)
	next.Replaces = "llama"
	register(t, f, srv, auth, 20, next)
}

// A proposal cannot write the heights the chain owns, and its record goes through every bound.
func TestRegisterModelRefusesChainWrittenFieldsAndBadRecords(t *testing.T) {
	f, srv, auth := registryFixture(t)
	for name, mutate := range map[string]func(*types.Model){
		"sunset":     func(m *types.Model) { m.SunsetHeight = 10_000 },
		"revoked":    func(m *types.Model) { m.RevokedHeight = 5 },
		"registered": func(m *types.Model) { m.RegisteredHeight = 5 },
		"bad record": func(m *types.Model) { m.Artifacts[0].HfRevision = "main" },
	} {
		m := model("m-"+name, types.ModelKind_MODEL_KIND_TEXT, 200)
		mutate(&m)
		_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: m})
		require.ErrorIs(t, err, types.ErrInvalidModel, name)
	}
}

// The activation is announced: at least `min_announce_blocks` after the vote.
func TestRegisterModelNeedsTheAnnounceDelay(t *testing.T) {
	f, srv, auth := registryFixture(t)
	_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth,
		Model: model("early", types.ModelKind_MODEL_KIND_TEXT, 10+testAnnounce-1)})
	require.ErrorIs(t, err, types.ErrTooEarly)
	register(t, f, srv, auth, 10, model("on-time", types.ModelKind_MODEL_KIND_TEXT, 10+testAnnounce))

	_, ok := f.keeper.IsActiveAt(f.ctx, "on-time", 10+testAnnounce-1)
	require.False(t, ok, "inactive before its activation height")
	_, ok = f.keeper.IsActiveAt(f.ctx, "on-time", 10+testAnnounce)
	require.True(t, ok)
}

// A predecessor and a base must be registered, and a successor keeps the kind of what it replaces.
func TestRegisterModelChecksReferences(t *testing.T) {
	f, srv, auth := registryFixture(t)
	orphan := model("v2", types.ModelKind_MODEL_KIND_TEXT, 200)
	orphan.Replaces = "v1"
	_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: orphan})
	require.ErrorIs(t, err, types.ErrUnknownModel)

	register(t, f, srv, auth, 10, model("judge-a", types.ModelKind_MODEL_KIND_JUDGE, 200))
	crossKind := model("text-b", types.ModelKind_MODEL_KIND_TEXT, 200)
	crossKind.Replaces = "judge-a"
	_, err = srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: crossKind})
	require.ErrorIs(t, err, types.ErrInvalidModel)

	lora := model("judge-lora", types.ModelKind_MODEL_KIND_JUDGE, 300)
	lora.Artifacts[0].Role = types.ArtifactRole_ARTIFACT_ROLE_ADAPTER
	lora.BaseModelId = "absent"
	_, err = srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: lora})
	require.ErrorIs(t, err, types.ErrUnknownModel)
	lora.BaseModelId = "judge-a"
	register(t, f, srv, auth, 10, lora)
}

// The same weights cannot be registered twice under live ids: two prices for one artifact.
func TestRegisterModelRefusesSameWeights(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("a", types.ModelKind_MODEL_KIND_TEXT, 200))
	copyOfA := model("b", types.ModelKind_MODEL_KIND_TEXT, 200)
	copyOfA.Artifacts[0].Sha256 = sha("a")
	_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: copyOfA})
	require.ErrorIs(t, err, types.ErrSameWeights)

	// Once `a` is revoked its weights are free again.
	_, err = srv.RevokeModel(at(f, 20), &types.MsgRevokeModel{Authority: auth, Id: "a", Reason: "broken quantisation"})
	require.NoError(t, err)
	register(t, f, srv, auth, 20, copyOfA)
}

// The end of a model is dated, at least `min_transition_blocks` after the vote and after its activation.
func TestDeregisterNeedsTheTransitionDelay(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("m", types.ModelKind_MODEL_KIND_TEXT, 200))

	// The vote comes before the activation: the delay counts from the activation.
	_, err := srv.DeregisterModel(at(f, 150), &types.MsgDeregisterModel{Authority: auth, Id: "m", SunsetHeight: 200 + testTransition - 1})
	require.ErrorIs(t, err, types.ErrTooEarly)
	// The vote comes after the activation: the delay counts from the vote.
	_, err = srv.DeregisterModel(at(f, 400), &types.MsgDeregisterModel{Authority: auth, Id: "m", SunsetHeight: 400 + testTransition - 1})
	require.ErrorIs(t, err, types.ErrTooEarly)
	_, err = srv.DeregisterModel(at(f, 400), &types.MsgDeregisterModel{Authority: auth, Id: "m", SunsetHeight: 400 + testTransition})
	require.NoError(t, err)

	_, ok := f.keeper.IsActiveAt(f.ctx, "m", 400+testTransition-1)
	require.True(t, ok, "still active during the transition")
	_, ok = f.keeper.IsActiveAt(f.ctx, "m", 400+testTransition)
	require.False(t, ok, "inactive from its sunset height")

	_, err = srv.DeregisterModel(at(f, 410), &types.MsgDeregisterModel{Authority: auth, Id: "m", SunsetHeight: 10_000})
	require.ErrorIs(t, err, types.ErrModelState, "a scheduled end is not moved by a second retirement")
	_, err = srv.DeregisterModel(at(f, 410), &types.MsgDeregisterModel{Authority: auth, Id: "ghost", SunsetHeight: 10_000})
	require.ErrorIs(t, err, types.ErrUnknownModel)
}

// A scheduled end can be cancelled until it is reached, never after.
func TestCancelSunsetBeforeTheEnd(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("m", types.ModelKind_MODEL_KIND_TEXT, 200))
	_, err := srv.CancelSunset(at(f, 300), &types.MsgCancelSunset{Authority: auth, Id: "m"})
	require.ErrorIs(t, err, types.ErrModelState, "nothing to cancel")

	_, err = srv.DeregisterModel(at(f, 300), &types.MsgDeregisterModel{Authority: auth, Id: "m", SunsetHeight: 400})
	require.NoError(t, err)
	_, err = srv.CancelSunset(at(f, 399), &types.MsgCancelSunset{Authority: auth, Id: "m"})
	require.NoError(t, err)
	_, ok := f.keeper.IsActiveAt(f.ctx, "m", 10_000)
	require.True(t, ok, "the cancelled end no longer applies")

	_, err = srv.DeregisterModel(at(f, 500), &types.MsgDeregisterModel{Authority: auth, Id: "m", SunsetHeight: 600})
	require.NoError(t, err)
	_, err = srv.CancelSunset(at(f, 600), &types.MsgCancelSunset{Authority: auth, Id: "m"})
	require.ErrorIs(t, err, types.ErrModelState, "an end that is reached cannot be cancelled")
}

// A revocation takes effect in its block, reaches the jobs in flight, and cannot be undone.
func TestRevokeStopsJobsInFlight(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("m", types.ModelKind_MODEL_KIND_TEXT, 200))
	_, ok := f.keeper.UsableForJob(f.ctx, "m", 250)
	require.True(t, ok)

	_, err := srv.RevokeModel(at(f, 300), &types.MsgRevokeModel{Authority: auth, Id: "m", Reason: ""})
	require.Error(t, err, "a revocation states its reason")
	_, err = srv.RevokeModel(at(f, 300), &types.MsgRevokeModel{Authority: auth, Id: "m", Reason: strings.Repeat("r", types.MaxRevokeReasonLen+1)})
	require.Error(t, err)
	_, err = srv.RevokeModel(at(f, 300), &types.MsgRevokeModel{Authority: auth, Id: "m", Reason: "leaked weights"})
	require.NoError(t, err)

	_, ok = f.keeper.UsableForJob(f.ctx, "m", 250)
	require.False(t, ok, "a job anchored before the revocation can no longer be served")
	_, ok = f.keeper.IsActiveAt(f.ctx, "m", 300)
	require.False(t, ok)
	_, ok = f.keeper.IsActiveAt(f.ctx, "m", 299)
	require.True(t, ok, "the history before the revocation is unchanged")

	_, err = srv.RevokeModel(at(f, 310), &types.MsgRevokeModel{Authority: auth, Id: "m", Reason: "again"})
	require.ErrorIs(t, err, types.ErrModelState)
	_, err = srv.CancelSunset(at(f, 310), &types.MsgCancelSunset{Authority: auth, Id: "m"})
	require.ErrorIs(t, err, types.ErrModelState)
	_, err = srv.DeregisterModel(at(f, 310), &types.MsgDeregisterModel{Authority: auth, Id: "m", SunsetHeight: 10_000})
	require.ErrorIs(t, err, types.ErrModelState)
	_, err = srv.SetModelPrice(at(f, 310), &types.MsgSetModelPrice{Authority: auth, Id: "m", MinJobFeeUdndr: 1, PriceOutPerMtokUdndr: 1, PriceInPerMtokUdndr: 1})
	require.ErrorIs(t, err, types.ErrModelState)
}

// A job anchored before a sunset is still usable after it: the end never reaches a job already open.
func TestJobOpenedBeforeSunsetUsableAfterIt(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("m", types.ModelKind_MODEL_KIND_TEXT, 200))
	_, err := srv.DeregisterModel(at(f, 300), &types.MsgDeregisterModel{Authority: auth, Id: "m", SunsetHeight: 400})
	require.NoError(t, err)
	_, ok := f.keeper.UsableForJob(at(f, 450), "m", 399)
	require.True(t, ok, "anchored at 399, served at 450")
	_, ok = f.keeper.UsableForJob(at(f, 450), "m", 400)
	require.False(t, ok, "no job is anchored on the model from its sunset")
}

// The judge in force is the active judge model with the highest activation height: a new judge takes
// over by itself at its activation, and a revoked one hands back to the previous judge.
func TestCurrentJudgeIsTheLatestActivation(t *testing.T) {
	f, srv, auth := registryFixture(t)
	judge := types.ModelKind_MODEL_KIND_JUDGE
	register(t, f, srv, auth, 10, model("judge-1", judge, 200))
	register(t, f, srv, auth, 10, model("judge-2", judge, 500))
	register(t, f, srv, auth, 10, model("embed-1", types.ModelKind_MODEL_KIND_EMBEDDING, 200))

	_, ok := f.keeper.CurrentOfKind(f.ctx, judge, 199)
	require.False(t, ok, "no judge before the first activation")
	for h, want := range map[int64]string{200: "judge-1", 499: "judge-1", 500: "judge-2", 10_000: "judge-2"} {
		got, ok := f.keeper.CurrentOfKind(f.ctx, judge, h)
		require.True(t, ok, "height %d", h)
		require.Equal(t, want, got.Id, "height %d", h)
	}
	got, ok := f.keeper.CurrentOfKind(f.ctx, types.ModelKind_MODEL_KIND_EMBEDDING, 10_000)
	require.True(t, ok)
	require.Equal(t, "embed-1", got.Id, "each kind has its own schedule")

	_, err := srv.RevokeModel(at(f, 600), &types.MsgRevokeModel{Authority: auth, Id: "judge-2", Reason: "jailbreak found"})
	require.NoError(t, err)
	got, ok = f.keeper.CurrentOfKind(f.ctx, judge, 600)
	require.True(t, ok)
	require.Equal(t, "judge-1", got.Id, "the revoked judge hands back to the previous one")

	_, ok = f.keeper.CurrentOfKind(f.ctx, types.ModelKind_MODEL_KIND_TEXT, 10_000)
	require.False(t, ok, "a work kind has no model in force")
}

// The schedule of a judge or an embedder is total: two models of one kind cannot activate together.
func TestTwoJudgesAtOneHeightRefused(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("judge-1", types.ModelKind_MODEL_KIND_JUDGE, 200))
	_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth,
		Model: model("judge-2", types.ModelKind_MODEL_KIND_JUDGE, 200)})
	require.ErrorIs(t, err, types.ErrScheduleSlot)
	// Another kind at the same height is fine, and so are two work models.
	register(t, f, srv, auth, 10, model("embed-1", types.ModelKind_MODEL_KIND_EMBEDDING, 200))
	register(t, f, srv, auth, 10, model("text-1", types.ModelKind_MODEL_KIND_TEXT, 200))
	register(t, f, srv, auth, 10, model("text-2", types.ModelKind_MODEL_KIND_TEXT, 200))
}

// Prices: a work model only, all three above zero, for the jobs opened after the change.
func TestSetModelPrice(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("text", types.ModelKind_MODEL_KIND_TEXT, 200))
	register(t, f, srv, auth, 10, model("judge", types.ModelKind_MODEL_KIND_JUDGE, 200))
	_, err := srv.SetModelPrice(at(f, 20), &types.MsgSetModelPrice{Authority: auth, Id: "judge", MinJobFeeUdndr: 1, PriceOutPerMtokUdndr: 1, PriceInPerMtokUdndr: 1})
	require.ErrorIs(t, err, types.ErrModelState)
	_, err = srv.SetModelPrice(at(f, 20), &types.MsgSetModelPrice{Authority: auth, Id: "text", MinJobFeeUdndr: 0, PriceOutPerMtokUdndr: 1, PriceInPerMtokUdndr: 1})
	require.Error(t, err)
	_, err = srv.SetModelPrice(at(f, 20), &types.MsgSetModelPrice{Authority: auth, Id: "text", MinJobFeeUdndr: 5000, PriceOutPerMtokUdndr: 7000, PriceInPerMtokUdndr: 1750})
	require.NoError(t, err)
	got, _ := f.keeper.GetModel(f.ctx, "text")
	require.Equal(t, uint64(5000), got.MinJobFeeUdndr)
	require.Equal(t, uint64(7000), got.PriceOutPerMtokUdndr)
	require.Equal(t, uint64(1750), got.PriceInPerMtokUdndr)
}
