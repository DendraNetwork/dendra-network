package keeper_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// F19: the audit rate of an optimistic job does not depend on the model it served. Two jobs that differ
// only by a model field get the same rate in every branch of `effectiveAuditBps` (base, adaptive, adaptive
// capped, probation in and out). The model fields are found by reflection, so a model field added to Job
// later is covered without editing this case. Each branch also checks the expected value, so a case
// cannot pass by never reaching the branch it names.
func TestAuditRateIgnoresModelF19(t *testing.T) {
	f := initFixture(t)

	var modelFields []string
	jt := reflect.TypeOf(types.Job{})
	for i := 0; i < jt.NumField(); i++ {
		fld := jt.Field(i)
		if fld.IsExported() && fld.Type.Kind() == reflect.String && strings.Contains(fld.Name, "Model") {
			modelFields = append(modelFields, fld.Name)
		}
	}
	// ModelId, JudgeModelId, EmbedModelId at the time of writing.
	require.GreaterOrEqual(t, len(modelFields), 3, "model fields found on Job: %v", modelFields)
	t.Logf("model fields varied: %v", modelFields)

	models := []string{"", "llama-3.1-8b-instruct", "qwen2.5-72b-instruct", "a-model-nobody-registered", strings.Repeat("m", 256)}
	base := types.Job{JobId: "job-f19", MinerId: "m0", Fee: 1_000_000, State: "settled+optimistic"}

	unset := uint64(0)
	cases := []struct {
		name  string
		p     types.Params
		count *uint64 // MinerOptimisticCount of the primary; nil leaves it absent
		want  uint64
	}{
		{"base rate", types.Params{AuditSampleBps: 500}, nil, 500},
		{"adaptive", types.Params{AuditSampleBps: 500, AuditAdaptive: 2_000_000}, nil, 750},
		{"adaptive capped", types.Params{AuditSampleBps: 5000, AuditAdaptive: 1}, nil, 10000},
		{"probation, inside", types.Params{AuditSampleBps: 500, AuditProbationJobs: 10}, f19Count(3), 10000},
		{"probation, at the bound", types.Params{AuditSampleBps: 500, AuditProbationJobs: 10}, f19Count(10), 10000},
		{"probation, past the bound", types.Params{AuditSampleBps: 500, AuditProbationJobs: 10}, f19Count(11), 500},
		{"probation, counter at zero", types.Params{AuditSampleBps: 500, AuditProbationJobs: 10}, &unset, 10000},
		{"probation, counter absent", types.Params{AuditSampleBps: 500, AuditProbationJobs: 10}, nil, 500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.count != nil {
				require.NoError(t, f.keeper.MinerOptimisticCount.Set(f.ctx, base.MinerId, *tc.count))
			} else {
				require.NoError(t, f.keeper.MinerOptimisticCount.Remove(f.ctx, base.MinerId))
			}
			require.Equal(t, tc.want, f.keeper.EffectiveAuditBpsForTest(f.ctx, tc.p, base), "reference job")

			for _, field := range modelFields {
				for _, m := range models {
					job := base
					reflect.ValueOf(&job).Elem().FieldByName(field).SetString(m)
					require.Equal(t, tc.want, f.keeper.EffectiveAuditBpsForTest(f.ctx, tc.p, job), "%s=%q", field, m)
				}
			}
			// Every model field set at once, to a different value each.
			job := base
			for i, field := range modelFields {
				reflect.ValueOf(&job).Elem().FieldByName(field).SetString(models[1+i%(len(models)-1)])
			}
			require.Equal(t, tc.want, f.keeper.EffectiveAuditBpsForTest(f.ctx, tc.p, job), "all model fields set")
		})
	}
}

func f19Count(v uint64) *uint64 { return &v }
