package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// S4 and S8 together: OpenJob's deterrence guard reads the draw's own candidacy
// (committee.go::drawEligibleAt), and the candidacy keeps only the miners that listed the job's model and its
// embedder at the freeze (job_models.go::servesWork). A miner that does not serve the job covers nothing,
// whatever its stake: a guard that counted it would open a job the draw then gives to nobody.
func TestStakeNashCountsOnlyServersOfTheJobModels(t *testing.T) {
	f := initFixture(t)
	p, _ := f.keeper.Params.Get(f.ctx)
	p.VerificationMode, p.AuditSampleBps, p.SlashLeakBps = 1, 1000, 8000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	fee := 10 * dndr
	at(f, 41, 1_000_000) // the freeze of a job opened now is 40
	m, _ := stakeMiner(t, f, 1, keeper.NashMinStakeForTest(fee, p))
	require.NoError(t, f.keeper.Job.Set(f.ctx, "a", types.Job{JobId: "a", Fee: fee, State: "open",
		ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed}))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "a", 40))
	serve := func(served ...types.ServedModel) {
		m.Served = served
		require.NoError(t, f.keeper.Miner.Set(f.ctx, m.MinerId, m))
	}
	covered := func() bool { return f.keeper.NashCoveredOnModelsForTest(f.ctx, p, fee, omText, omJudge, omEmbed) }
	drawn := func() []string {
		got, err := f.keeper.DeriveCommitteeForReview(f.ctx, "a", 1)
		require.NoError(t, err)
		return got
	}

	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, fee), "a job without a model: the stake covers it")
	require.False(t, covered(), "the miner lists no model")
	require.Empty(t, drawn(), "and the draw does not take it")

	serve(types.ServedModel{ModelId: omText, SinceHeight: 10})
	require.False(t, covered(), "the job's model without its embedder")
	require.Empty(t, drawn())

	serve(types.ServedModel{ModelId: omEmbed, SinceHeight: 10}, types.ServedModel{ModelId: omText, SinceHeight: 10})
	require.True(t, covered(), "both listed before the freeze")
	require.Equal(t, []string{m.MinerId}, drawn(), "the guard and the draw agree")

	serve(types.ServedModel{ModelId: omEmbed, SinceHeight: 10}, types.ServedModel{ModelId: omText, SinceHeight: 41})
	require.False(t, covered(), "the model listed after the freeze")
	require.Empty(t, drawn())
}

// The same rule through OpenJob: the models are decided before the guard, which reads them. The pool
// serves the text model with no stake, and the one miner whose stake covers the fee serves only the judge
// and the embedder: the job is refused, then opens once that miner lists the text model too.
func TestOpenJobNashGuardReadsTheJobModels(t *testing.T) {
	f := initFixture(t)
	seedJurorPool(t, f, 5)
	_, srv, client := armedRegistry(t, f)
	p, _ := f.keeper.Params.Get(f.ctx)
	p.VerificationMode, p.AuditSampleBps, p.SlashLeakBps = 1, 1000, 8000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	fee := 10 * dndr
	at(f, 41, 1_000_000)
	clientBz, err := f.addressCodec.StringToBytes(client)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(clientBz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(100*fee))))
	big, _ := stakeMiner(t, f, 1, keeper.NashMinStakeForTest(fee, p))
	serve(t, f, big, 0, omJudge, omEmbed)

	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: client, JobId: "n1", Fee: fee, ModelId: omText})
	require.ErrorContains(t, err, "optimistic Nash equilibrium", "the covering stake does not serve the job's model")

	serve(t, f, big, 0, omJudge, omEmbed, omText)
	_, err = srv.OpenJob(f.ctx, &types.MsgOpenJob{Creator: client, JobId: "n2", Fee: fee, ModelId: omText})
	require.NoError(t, err, "the covering stake serves the job's model and its embedder")
}
