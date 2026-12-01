package types_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestParamsCutBoundsBeforeSum(t *testing.T) {
	for _, tc := range []struct {
		name            string
		validator, team uint64
		valid           bool
	}{
		{"zero", 0, 0, true},
		{"all_validator", 10000, 0, true},
		{"all_team", 0, 10000, true},
		{"exact", 8000, 2000, true},
		{"sum_too_large", 8001, 2000, false},
		{"validator_too_large", 10001, 0, false},
		{"team_too_large", 0, 10001, false},
		{"validator_wrap", math.MaxUint64, 1, false},
		{"team_wrap", 1, math.MaxUint64, false},
		{"wrap_to_limit", math.MaxUint64, 10001, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := types.DefaultParams()
			p.ValidatorRewardBps, p.TeamFeeBps = tc.validator, tc.team
			if tc.valid {
				require.NoError(t, p.Validate())
			} else {
				require.Error(t, p.Validate())
			}
		})
	}
}

func TestParamsAvailabilityDurationBounds(t *testing.T) {
	require.NoError(t, types.DefaultParams().Validate())
	for _, field := range []string{"epoch", "deadline"} {
		for _, tc := range []struct {
			name  string
			value uint64
			valid bool
		}{
			{"dormant", 0, true},
			{"one", 1, true},
			{"shipped", 300, true},
			{"cap", 1 << 32, true},
			{"above_cap", 1<<32 + 1, false},
			{"max_int64", math.MaxInt64, false},
			{"negative_conversion", 1 << 63, false},
			{"max_uint64", math.MaxUint64, false},
		} {
			t.Run(field+"/"+tc.name, func(t *testing.T) {
				p := types.DefaultParams()
				if field == "epoch" {
					p.AvailEpochBlocks = tc.value
				} else {
					p.AvailDeadlineBlocks = tc.value
				}
				if tc.valid {
					require.NoError(t, p.Validate())
				} else {
					require.ErrorContains(t, p.Validate(), "avail_"+field+"_blocks")
				}
			})
		}
	}
}
