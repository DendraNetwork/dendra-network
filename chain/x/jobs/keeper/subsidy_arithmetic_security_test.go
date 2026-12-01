package keeper_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestClaimSubsidyDoesNotWrap(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		demand, gate, claimed, pool uint64
		paid                        uint64
	}{
		{"normal", 100, 15000, 20, 1000, 130},
		{"partial_pool", 100, 15000, 20, 13, 13},
		{"exact_uint64_cap", math.MaxUint64, 10000, 0, math.MaxUint64, math.MaxUint64},
		{"cap_above_uint64", math.MaxUint64, 15000, math.MaxUint64 - 7, 1000, 7},
		{"invalid_stored_gate", math.MaxUint64, math.MaxUint64, math.MaxUint64 - 7, 1000, 7},
		{"exhausted", 100, 10000, 100, 1000, 0},
		{"zero_gate", math.MaxUint64, 0, 0, 1000, 0},
		{"rounded_to_zero", 3, 3333, 0, 1000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			op := ssAddr20(t, f, "subsidy-operator")
			p := keeper.RedundantTestParams()
			p.WorkGateBps = tc.gate
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			m := types.Miner{MinerId: "subsidy", Operator: op, Demand: tc.demand, SubsidyClaimed: tc.claimed}
			require.NoError(t, f.keeper.Miner.Set(f.ctx, m.MinerId, m))
			f.emission.pool = tc.pool
			_, err := keeper.NewMsgServerImpl(f.keeper).ClaimSubsidy(f.ctx, &types.MsgClaimSubsidy{Creator: op, MinerId: m.MinerId})
			if tc.paid == 0 {
				require.ErrorContains(t, err, "nothing to claim")
			} else {
				require.NoError(t, err)
			}
			got, err := f.keeper.Miner.Get(f.ctx, m.MinerId)
			require.NoError(t, err)
			require.Equal(t, tc.claimed+tc.paid, got.SubsidyClaimed)
			require.Equal(t, tc.demand, got.Demand)
			require.Equal(t, tc.paid, f.emission.paid[op])
			require.Equal(t, tc.pool-tc.paid, f.emission.pool)
		})
	}
}
