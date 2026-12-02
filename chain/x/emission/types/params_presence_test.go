package types_test

import (
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

func presenceParams() types.Params {
	p := types.DefaultParams()
	p.Model = types.EmissionModel_EMISSION_MODEL_PRESENCE
	p.Presence = &types.PresenceParams{
		GpuEnabled: true, GpuRatePerEpoch: 300_000, GpuStakeCap: 500_000_000,
		DelegatorEnabled: true, DelegatorRateBpsPerYear: 200,
		DecayEnabled: true, PeriodEpochs: 90, PeriodsPerYear: 4, DecayBps: 1000,
		BrakeEnabled: true, BrakeThresholdBps: 500, BrakeDecayBps: 2000,
		OutflowCapBpsPerYear: 1000, SweepEnabled: true,
	}
	return p
}

func TestPresenceParamsBounds(t *testing.T) {
	require.NoError(t, presenceParams().Validate())
	a := sdk.AccAddress([]byte("project_pocket______")).String()
	for _, tc := range []struct {
		name string
		mut  func(*types.Params)
		want string
	}{
		{"unknown model", func(p *types.Params) { p.Model = 2 }, "not an emission model"},
		{"delegator rate", func(p *types.Params) { p.Presence.DelegatorRateBpsPerYear = 10001 }, "delegator_rate_bps_per_year"},
		{"decay", func(p *types.Params) { p.Presence.DecayBps = 10001 }, "decay_bps"},
		{"brake threshold", func(p *types.Params) { p.Presence.BrakeThresholdBps = 10001 }, "brake_threshold_bps"},
		{"brake decay", func(p *types.Params) { p.Presence.BrakeDecayBps = 10001 }, "brake_decay_bps"},
		{"cap", func(p *types.Params) { p.Presence.OutflowCapBpsPerYear = 10001 }, "outflow_cap_bps_per_year"},
		{"floor", func(p *types.Params) { p.Presence.FloorPpm = types.FactorOne + 1 }, "floor_ppm"},
		{"gpu without cap", func(p *types.Params) { p.Presence.GpuStakeCap = 0 }, "gpu_stake_cap"},
		{"inverted brake", func(p *types.Params) { p.Presence.BrakeDecayBps = 500 }, "slow the decay"},
		{"periods per year", func(p *types.Params) { p.Presence.PeriodsPerYear = types.MaxPeriodsPerYear + 1 }, "periods_per_year"},
		{"year overflow", func(p *types.Params) { p.Presence.PeriodEpochs = 1 << 31; p.Presence.PeriodsPerYear = 4 }, "2^32"},
		{"no period", func(p *types.Params) { p.Presence.PeriodEpochs = 0 }, "both must be above 0"},
		{"no year", func(p *types.Params) { p.Presence.PeriodsPerYear = 0 }, "both must be above 0"},
		{"bad address", func(p *types.Params) { p.ProjectAddresses = []string{"dndr1nope"} }, "project_addresses"},
		{"twice", func(p *types.Params) { p.ProjectAddresses = []string{a, a} }, "twice"},
		{"too many", func(p *types.Params) {
			for i := 0; i <= types.MaxProjectAddresses; i++ {
				p.ProjectAddresses = append(p.ProjectAddresses, sdk.AccAddress([]byte(strings.Repeat(string(rune('a'+i%26)), 19)+string(rune('A'+i/26)))).String())
			}
		}, "more than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := presenceParams()
			tc.mut(&p)
			require.ErrorContains(t, p.Validate(), tc.want)
		})
	}
}

// The presence fields are bounded under the reserve split model too, so that switching the model by
// governance never activates values nobody checked; only the year of epochs may stay unset there.
func TestPresenceParamsAreBoundedUnderEitherModel(t *testing.T) {
	p := presenceParams()
	p.Model = types.EmissionModel_EMISSION_MODEL_RESERVE_SPLIT
	p.Presence.PeriodEpochs = 0
	require.NoError(t, p.Validate())
	p.Presence.OutflowCapBpsPerYear = 10001
	require.Error(t, p.Validate())
	require.NoError(t, types.DefaultParams().Validate(), "the shipped defaults stay the epoch 15 model")
	q := presenceParams()
	q.Presence = nil
	require.ErrorContains(t, q.Validate(), "no presence parameters")
	require.Equal(t, types.EmissionModel_EMISSION_MODEL_RESERVE_SPLIT, types.DefaultParams().Model)
}

func TestGovernanceAndValidatorGateBounds(t *testing.T) {
	a := sdk.AccAddress([]byte("project_pocket______")).String()
	base := func() types.Params {
		p := types.DefaultParams()
		p.ProjectAddresses = []string{a}
		p.Governance = &types.GovernanceParams{ProjectOnlyTally: true}
		p.ValidatorGate = &types.ValidatorGateParams{Enabled: true, ExternalMaxBps: 3333}
		return p
	}
	require.NoError(t, base().Validate())
	for _, tc := range []struct {
		name string
		mut  func(*types.Params)
		want string
	}{
		{"tally with nobody", func(p *types.Params) { p.ProjectAddresses = nil; p.ValidatorGate = nil }, "project_only_tally needs"},
		{"gate with nobody", func(p *types.Params) { p.ProjectAddresses = nil; p.Governance = nil }, "validator_gate.enabled needs"},
		{"a third or more", func(p *types.Params) { p.ValidatorGate.ExternalMaxBps = 3334 }, "3333"},
		{"open with no room", func(p *types.Params) {
			p.ValidatorGate.ExternalValidatorsOpen = true
			p.ValidatorGate.ExternalMaxBps = 0
		}, "may bond nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base()
			tc.mut(&p)
			require.ErrorContains(t, p.Validate(), tc.want)
		})
	}
	// Off, neither block asks for anything.
	p := types.DefaultParams()
	p.Governance = &types.GovernanceParams{}
	p.ValidatorGate = &types.ValidatorGateParams{ExternalMaxBps: 9999}
	require.NoError(t, p.Validate())
}
