package app

import (
	"encoding/json"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	"cosmossdk.io/math"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/client/flags"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

func TestCheckLaunchValidatorEconomy(t *testing.T) {
	app := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()})
	cdc := app.appCodec
	pocket := sdk.AccAddress([]byte("project_pocket______")).String()
	emission := authtypes.NewModuleAddress(emissiontypes.ModuleName).String()

	type edits struct {
		staking func(*stakingtypes.GenesisState)
		distr   func(*distrtypes.GenesisState)
		em      func(*emissiontypes.GenesisState)
	}
	build := func(e edits) map[string]json.RawMessage {
		state := app.DefaultGenesis()
		var st stakingtypes.GenesisState
		cdc.MustUnmarshalJSON(state[stakingtypes.ModuleName], &st)
		st.Params.MinCommissionRate = math.LegacyNewDecWithPrec(5, 2)
		st.Params.UnbondingTime = 14 * 24 * time.Hour
		var d distrtypes.GenesisState
		cdc.MustUnmarshalJSON(state[distrtypes.ModuleName], &d)
		d.Params.CommunityTax = math.LegacyNewDecWithPrec(5, 2)
		d.DelegatorWithdrawInfos = []distrtypes.DelegatorWithdrawInfo{{DelegatorAddress: pocket, WithdrawAddress: emission}}
		var em emissiontypes.GenesisState
		cdc.MustUnmarshalJSON(state[emissiontypes.ModuleName], &em)
		em.Params.ProjectAddresses = []string{pocket}
		em.Params.Governance = &emissiontypes.GovernanceParams{ProjectOnlyTally: true}
		em.Params.ValidatorGate = &emissiontypes.ValidatorGateParams{Enabled: true, ExternalMaxBps: 3333}
		if e.staking != nil {
			e.staking(&st)
		}
		if e.distr != nil {
			e.distr(&d)
		}
		if e.em != nil {
			e.em(&em)
		}
		state[stakingtypes.ModuleName] = cdc.MustMarshalJSON(&st)
		state[distrtypes.ModuleName] = cdc.MustMarshalJSON(&d)
		state[emissiontypes.ModuleName] = cdc.MustMarshalJSON(&em)
		return state
	}

	require.NoError(t, CheckLaunchValidatorEconomy(cdc, build(edits{})))
	require.NoError(t, CheckLaunchValidatorEconomy(cdc, build(edits{staking: func(s *stakingtypes.GenesisState) {
		s.Validators = []stakingtypes.Validator{{OperatorAddress: sdk.ValAddress([]byte("project_pocket______")).String()}}
		s.Delegations = []stakingtypes.Delegation{{DelegatorAddress: pocket,
			ValidatorAddress: sdk.ValAddress([]byte("project_pocket______")).String(), Shares: math.LegacyOneDec()}}
	}})), "the project's own genesis validator and delegation pass")
	for _, tc := range []struct {
		name string
		e    edits
		want string
	}{
		{"commission", edits{staking: func(s *stakingtypes.GenesisState) { s.Params.MinCommissionRate = math.LegacyZeroDec() }}, "min_commission_rate"},
		{"unbonding", edits{staking: func(s *stakingtypes.GenesisState) { s.Params.UnbondingTime = 21 * 24 * time.Hour }}, "unbonding_time"},
		{"community tax", edits{distr: func(d *distrtypes.GenesisState) { d.Params.CommunityTax = math.LegacyNewDecWithPrec(2, 2) }}, "community_tax"},
		{"withdraw", edits{distr: func(d *distrtypes.GenesisState) { d.DelegatorWithdrawInfos = nil }}, "withdraws to"},
		{"withdraw elsewhere", edits{distr: func(d *distrtypes.GenesisState) {
			d.DelegatorWithdrawInfos[0].WithdrawAddress = pocket
		}}, "withdraws to"},
		{"no project", edits{em: func(g *emissiontypes.GenesisState) {
			g.Params.ProjectAddresses = nil
			g.Params.Governance = nil
			g.Params.ValidatorGate = nil
		}}, "project_addresses is empty"},
		{"tally", edits{em: func(g *emissiontypes.GenesisState) { g.Params.Governance = nil }}, "project_only_tally"},
		{"gate off", edits{em: func(g *emissiontypes.GenesisState) { g.Params.ValidatorGate.Enabled = false }}, "validator_gate"},
		{"public open", edits{em: func(g *emissiontypes.GenesisState) { g.Params.ValidatorGate.PublicDelegationOpen = true }}, "validator_gate"},
		{"external open", edits{em: func(g *emissiontypes.GenesisState) { g.Params.ValidatorGate.ExternalValidatorsOpen = true }}, "validator_gate"},
		{"no bound", edits{em: func(g *emissiontypes.GenesisState) { g.Params.ValidatorGate.ExternalMaxBps = 0 }}, "validator_gate"},
		{"bound above a third", edits{em: func(g *emissiontypes.GenesisState) { g.Params.ValidatorGate.ExternalMaxBps = 3334 }}, "3333"},
		{"external genesis validator", edits{staking: func(s *stakingtypes.GenesisState) {
			s.Validators = []stakingtypes.Validator{{OperatorAddress: sdk.ValAddress([]byte("outsider_operator___")).String()}}
		}}, "staking.validators"},
		{"external genesis delegation", edits{staking: func(s *stakingtypes.GenesisState) {
			s.Delegations = []stakingtypes.Delegation{{DelegatorAddress: sdk.AccAddress([]byte("outsider_delegator__")).String(),
				ValidatorAddress: sdk.ValAddress([]byte("project_pocket______")).String(), Shares: math.LegacyOneDec()}}
		}}, "staking.delegations"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, CheckLaunchValidatorEconomy(cdc, build(tc.e)), tc.want)
		})
	}
}
