package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// Adversarial review of S8 (the model registry wave, at eb63863). Each test below states the behaviour the branch
// promises and fails on the tree reviewed.

// R1. A job opened before its model's sunset is served after it (`types/model.go::UsableForJobAt`), but
// an export/import re-arms the job's pool anchor at the import height (`genesis.go`, JobPoolFreezeHeight
// is not exported), and `commitModelAllowed` reads the model at that new anchor: past the sunset, the
// job can no longer be served on the restarted chain.
func TestRelectureS8ImportKeepsAJobOpenedBeforeSunsetServable(t *testing.T) {
	f := initFixture(t)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(20)
	m := registeredMiner(t, 0x41, 1_000_000)
	op, err := f.addressCodec.BytesToString([]byte("minerOperator_______________"))
	require.NoError(t, err)
	m.Operator = op // the signer, in the fixture's address codec
	require.NoError(t, gvSetMiner(f, ctx, m.MinerId, m))
	p := keeper.RedundantTestParams()
	p.EnforceModelRegistry = true
	p = s13Sealed(p, true) // an armed registry requires sealed verdicts (G8 s13), which the import validates
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	text := testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT)
	text.SunsetHeight = 12 // after the job's anchor at 9, before the export at 20
	for _, md := range []mrtypes.Model{text,
		testModel(omJudge, mrtypes.ModelKind_MODEL_KIND_JUDGE),
		testModel(omEmbed, mrtypes.ModelKind_MODEL_KIND_EMBEDDING)} {
		f.modelReg.put(md)
	}
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(ctx, "sj", 9))
	require.NoError(t, f.keeper.Job.Set(ctx, "sj", types.Job{JobId: "sj", Client: m.Creator, State: "open", Fee: 10,
		ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed}))
	key := "sj__" + m.MinerId

	// Control, on the source chain: the job is servable after the sunset.
	cc, _ := ctx.CacheContext()
	_, err = keeper.NewMsgServerImpl(f.keeper).CreateCommit(cc, commitOn(m.Operator, key, omText, testModelSha(omText)))
	require.NoError(t, err, "control: a sunset never reaches a job already open")

	exported, err := f.keeper.ExportGenesis(ctx)
	require.NoError(t, err)
	g := initFixture(t)
	for id, md := range f.modelReg.models {
		g.modelReg.models[id] = md
	}
	gctx := sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(21) // normal restart at export height + 1
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, gctx, *exported))
	_, err = keeper.NewMsgServerImpl(g.keeper).CreateCommit(gctx, commitOn(m.Operator, key, omText, testModelSha(omText)))
	require.NoError(t, err, "after an export/import the job opened before the sunset must still be servable")
}

// R2. A revocation of the judge frozen on a job makes the chain refuse every verdict of that job
// (`commitModelAllowed`), and the audit then closes with its seats silent: `recordMissedDraws` bills a
// missed draw to each honest judge the chain itself refused.
func TestRelectureS8JudgeRevocationBillsNoMissedDraw(t *testing.T) {
	f, ctx, srv, op := commitFixture(t)
	require.NoError(t, f.keeper.AuditCommittee.Set(ctx, "cj", "m0")) // m0 is a declared judge (gvSetMiner)
	j := f.modelReg.models[omJudge]
	j.RevokedHeight = 18
	f.modelReg.put(j)
	_, err := srv.CreateCommit(ctx, commitOn(op, "cj__verdict__m0", omJudge, testModelSha(omJudge)))
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the chain refuses the verdict on the revoked judge")
	f.keeper.ClearAuditCommitteeForTest(ctx, "cj")
	n, _ := f.keeper.MinerMissedDraws.Get(ctx, "m0")
	require.Zero(t, n, "a judge whose verdict the chain refused (judge revoked) must not be billed a missed draw")
}

// R3. `GenesisState.Validate` holds every miner's served list to the exported `max_served_models`
// (`types/miner_id.go::ValidateServedModels`), but a vote that lowers the bound leaves the lists already
// declared as they are (`msg_update_params.go`): the next export no longer validates.
func TestRelectureS8LoweredMaxServedModelsKeepsTheExportValid(t *testing.T) {
	f := initFixture(t)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(20)
	m := registeredMiner(t, 0x31, 1_000_000)
	m.Served = []types.ServedModel{{ModelId: "a", SinceHeight: 5}, {ModelId: "b", SinceHeight: 5}, {ModelId: "c", SinceHeight: 5}}
	require.NoError(t, gvSetMiner(f, ctx, m.MinerId, m))
	exported, err := f.keeper.ExportGenesis(ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, exported, "control: the export validates at the default max_served_models")

	p := keeper.OptimisticInForce(t, f.keeper, ctx)
	p.MaxServedModels = 1
	_, err = keeper.NewMsgServerImpl(f.keeper).UpdateParams(ctx, &types.MsgUpdateParams{Authority: f.authority, Params: p})
	require.NoError(t, err, "the vote that lowers max_served_models is accepted")
	exported, err = f.keeper.ExportGenesis(ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, exported, "an accepted vote must not make the next export invalid")
}

// R4. The kit floor notice (R151) is "the notice already promised to the operators, which the same vote
// cannot shorten" (`kit_floor.go::kitFloorChangeAllowed`). Two votes executed in the same block shorten
// it anyway: the first lowers `min_kit_floor_notice_blocks`, the second raises the floor at the next block.
func TestRelectureS8NoticeCannotBeShortenedByASecondVote(t *testing.T) {
	f := initFixture(t)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(1000)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p := keeper.OptimisticInForce(t, f.keeper, ctx)
	require.Equal(t, types.DefaultMinKitFloorNoticeBlocks, p.MinKitFloorNoticeBlocks)

	p1 := p
	p1.MinKitFloorNoticeBlocks = 1
	_, err := srv.UpdateParams(ctx, &types.MsgUpdateParams{Authority: f.authority, Params: p1})
	require.NoError(t, err, "vote 1: lowering the notice changes no floor")

	p2 := p1
	p2.NextMinKitVersion, p2.NextMinKitVersionHeight = 9, 1001
	_, err = srv.UpdateParams(ctx, &types.MsgUpdateParams{Authority: f.authority, Params: p2})
	require.Error(t, err, "vote 2 raises the floor one block later, inside the 17 280 blocks promised before vote 1")
}
