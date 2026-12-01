package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The welcome cap rules of Params.Validate (types/params_stake.go::validateEpoch16) and their bench
// (types/params_welcome_cap_test.go::TestWelcomeCapMatchesTheDirectComputation) model two keeper functions: the rate
// of a job, s + floor(s x fee / A) at most 10000 (baseAuditBps), and the take at the cap, ceil((10000 - a) x cap / a)
// (welcomeAuditThreshold). This case checks that model against the two functions, fee by fee and cap by cap, on the
// windows the types bench sweeps, so the rule and the chain cannot drift apart unseen.
func TestWelcomeCapModelIsTheKeeperArithmetic(t *testing.T) {
	for _, tc := range []struct{ s, a, upTo uint64 }{{2000, 6000, 8000}, {500, 3000, 11000}, {2500, 4000, 4500}, {500, 1_000_000, 20_000}, {2000, 6_000_000, 4_000}} {
		p := types.Params{AuditSampleBps: tc.s, AuditAdaptive: tc.a, Stake: &types.StakeParams{}}
		for fee := uint64(0); fee <= tc.upTo; fee++ {
			rate := min(tc.s+tc.s*fee/tc.a, 10000)
			require.Equalf(t, rate, keeper.BaseAuditBpsForTest(p, fee), "s=%d A=%d fee=%d: the rate", tc.s, tc.a, fee)
			p.Stake.NewcomerMaxFeeUdndr = fee
			h, finite := keeper.WelcomeAuditThresholdForTest(p)
			require.Truef(t, finite, "s=%d A=%d cap=%d", tc.s, tc.a, fee)
			require.Equalf(t, ((10000-rate)*fee+rate-1)/rate, h, "s=%d A=%d cap=%d: the threshold", tc.s, tc.a, fee)
		}
	}
	// The consensus review's example, on the keeper itself: the cap 999 000 holds a threshold below the take the fee
	// 998 999 asks.
	p := types.Params{AuditSampleBps: 2000, AuditAdaptive: 6_000_000, Stake: &types.StakeParams{NewcomerMaxFeeUdndr: 999_000}}
	h, _ := keeper.WelcomeAuditThresholdForTest(p)
	p.Stake.NewcomerMaxFeeUdndr = 998_999
	below, _ := keeper.WelcomeAuditThresholdForTest(p)
	require.Equal(t, uint64(3_283_041), h)
	require.Equal(t, uint64(3_284_874), below)
}
