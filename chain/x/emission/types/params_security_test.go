package types_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

func TestParamsSplitBoundsBeforeSum(t *testing.T) {
	for _, tc := range []struct {
		name        string
		work, avail uint64
		valid       bool
	}{
		{"zero", 0, 0, true},
		{"all_work", 10000, 0, true},
		{"all_avail", 0, 10000, true},
		{"exact", 8000, 2000, true},
		{"sum_too_large", 8001, 2000, false},
		{"work_too_large", 10001, 0, false},
		{"avail_too_large", 0, 10001, false},
		{"work_wrap", math.MaxUint64, 1, false},
		{"avail_wrap", 1, math.MaxUint64, false},
		{"wrap_to_limit", math.MaxUint64, 10001, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := types.DefaultParams()
			p.WorkSplitBps, p.AvailSplitBps = tc.work, tc.avail
			if tc.valid {
				require.NoError(t, p.Validate())
			} else {
				require.Error(t, p.Validate())
			}
		})
	}
}
