package keeper_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// F19 for the high audit rate (G125). audit_rate_model_test.go::TestAuditRateIgnoresModelF19 covers the ordinary
// rate. The high rate of auditRate has three inputs of its own: the newcomer's rate (newcomerAuditBpsOf), the
// welcome's 100 % while what a conviction takes is below H* (welcomeAuditArmed, convictionTake), and the gate on
// a full jury (juryPool.eligibleBesides >= size). The work model (Job.ModelId) reaches none of them. The judge and
// the embedder reach the rate through the jury alone (job_models.go::servesAudit): any pair the jurors serve gives
// the same rate, and a judge too rare to seat a full jury keeps the ordinary rate, as auditRate documents.

// tsHighRateModels are the model names the bench varies; the jurors list every non-empty one.
var tsHighRateModels = []string{"", "llama-3.1-8b-instruct", "qwen2.5-72b-instruct", "a-model-nobody-registered", strings.Repeat("m", 256)}

// tsServeEveryModel has the jurors list every model of the bench, before every pool anchor.
func tsServeEveryModel(t *testing.T, f *fixture, ids []string) {
	t.Helper()
	var served []types.ServedModel
	for _, m := range tsHighRateModels[1:] {
		served = append(served, types.ServedModel{ModelId: m, SinceHeight: 0})
	}
	for _, id := range ids {
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		m.Served = served
		require.NoError(t, f.keeper.Miner.Set(f.ctx, id, m))
	}
}

// tsRequireRateIgnoresModels checks the stored job's rate is want, then the same with its work model set to each
// name, and with its judge and embedder set together to each name the jurors serve.
func tsRequireRateIgnoresModels(t *testing.T, f *fixture, p types.Params, id string, want uint64) {
	t.Helper()
	base, err := f.keeper.Job.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, want, f.keeper.EffectiveAuditBpsForTest(f.ctx, p, base), "reference job")
	for _, m := range tsHighRateModels {
		job := base
		job.ModelId = m
		require.Equal(t, want, f.keeper.EffectiveAuditBpsForTest(f.ctx, p, job), "work model %q", m)
		job = base
		job.JudgeModelId, job.EmbedModelId = m, m
		require.Equal(t, want, f.keeper.EffectiveAuditBpsForTest(f.ctx, p, job), "judge and embedder %q", m)
		job.ModelId = tsHighRateModels[(len(m)+1)%len(tsHighRateModels)]
		require.Equal(t, want, f.keeper.EffectiveAuditBpsForTest(f.ctx, p, job), "all three, judge %q", m)
	}
}

func TestTSTheHighAuditRateIgnoresTheWorkModel(t *testing.T) {
	ordinary := g125Ordinary(r189NewcomerMaxFee)
	require.Less(t, ordinary, uint64(10000), "premise: the high rate is above the ordinary one")

	t.Run("welcomed, take below H*, full jury", func(t *testing.T) {
		f := initFixture(t)
		p := g125Params(t, f)
		welcomeAt(f, 9*welcomeDay)
		w := welcomeMiner(t, f, 1, 0)
		tsServeEveryModel(t, f, g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize)))
		g125Job(t, f, "armed", w.MinerId, r189NewcomerMaxFee, g125MinerNet)
		tsRequireRateIgnoresModels(t, f, p, "armed", 10000)

		// The one way the models reach the rate: a judge no juror serves seats no jury, and the rate is ordinary.
		job, err := f.keeper.Job.Get(f.ctx, "armed")
		require.NoError(t, err)
		job.JudgeModelId, job.EmbedModelId = "a-judge-no-juror-serves", tsHighRateModels[1]
		require.Equal(t, ordinary, f.keeper.EffectiveAuditBpsForTest(f.ctx, p, job), "a judge too rare for a full jury")
	})

	t.Run("welcomed, take at H*", func(t *testing.T) {
		f := initFixture(t)
		p := g125Params(t, f)
		welcomeAt(f, 9*welcomeDay)
		w := welcomeMiner(t, f, 1, 0)
		tsServeEveryModel(t, f, g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize)))
		g125Hold(t, f, p, w, g125HStar())
		g125Job(t, f, "taken", w.MinerId, r189NewcomerMaxFee, g125MinerNet)
		tsRequireRateIgnoresModels(t, f, p, "taken", ordinary)
	})

	t.Run("welcomed, one juror short of a full jury", func(t *testing.T) {
		f := initFixture(t)
		p := g125Params(t, f)
		welcomeAt(f, 9*welcomeDay)
		w := welcomeMiner(t, f, 1, 0)
		tsServeEveryModel(t, f, g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize)-1))
		g125Job(t, f, "short", w.MinerId, r189NewcomerMaxFee, g125MinerNet)
		tsRequireRateIgnoresModels(t, f, p, "short", ordinary)
	})

	t.Run("newcomer out of the phase, full jury", func(t *testing.T) {
		f := initFixture(t)
		p := g125Params(t, f)
		welcomeAt(f, r189WelcomeSeconds+10)
		n := g125Newcomer(t, f, 1, r189MinStake)
		tsServeEveryModel(t, f, g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize)))
		g125Job(t, f, "newcomer", n.MinerId, r189NewcomerMaxFee, g125MinerNet)
		require.Greater(t, r189NewcomerAuditBps, ordinary, "premise: the newcomer's rate is above the ordinary one")
		tsRequireRateIgnoresModels(t, f, p, "newcomer", r189NewcomerAuditBps)
	})
}
