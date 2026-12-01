package app

import (
	"encoding/json"
	"fmt"
	"time"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// The validator economy a mainnet genesis starts with. The values live in the genesis, where
// governance can change them later; these constants only say what the launch genesis must hold.
var (
	launchMinCommissionRate = math.LegacyNewDecWithPrec(5, 2) // staking.params.min_commission_rate
	launchCommunityTax      = math.LegacyNewDecWithPrec(5, 2) // distribution.params.community_tax
)

const launchUnbondingTime = 14 * 24 * time.Hour // staking.params.unbonding_time

// CheckLaunchValidatorEconomy refuses a genesis app state that does not carry the validator economy
// of the launch, naming the first piece missing:
//   - staking: a minimum commission of 5 % and an unbonding time of 14 days;
//   - distribution: a community tax of 5 %, and every project address withdrawing its staking rewards
//     to the emission module account, which sweeps them into the Reserve;
//   - emission: at least one project address, the vote counting the project only, and the validator
//     gate on with public delegation and external validators closed and external_max_bps at most 3333;
//   - staking: no validator or delegation outside the project. The staking genesis is loaded before the
//     gate reads its params, so its validators and delegations bypass the gate; the genesis
//     transactions, delivered after, go through it.
//
// What it cannot check: that the project will meet the quorum of x/gov, since its stake is bonded by
// the genesis transactions, which have not run yet.
//
// It reads and writes nothing else: a genesis builder calls it on the state it has assembled.
func CheckLaunchValidatorEconomy(cdc codec.JSONCodec, state map[string]json.RawMessage) error {
	var st stakingtypes.GenesisState
	if err := cdc.UnmarshalJSON(state[stakingtypes.ModuleName], &st); err != nil {
		return fmt.Errorf("staking genesis: %w", err)
	}
	if !st.Params.MinCommissionRate.Equal(launchMinCommissionRate) {
		return fmt.Errorf("staking.params.min_commission_rate is %s, the launch sets %s", st.Params.MinCommissionRate, launchMinCommissionRate)
	}
	if st.Params.UnbondingTime != launchUnbondingTime {
		return fmt.Errorf("staking.params.unbonding_time is %s, the launch sets %s", st.Params.UnbondingTime, launchUnbondingTime)
	}

	var dist distrtypes.GenesisState
	if err := cdc.UnmarshalJSON(state[distrtypes.ModuleName], &dist); err != nil {
		return fmt.Errorf("distribution genesis: %w", err)
	}
	if !dist.Params.CommunityTax.Equal(launchCommunityTax) {
		return fmt.Errorf("distribution.params.community_tax is %s, the launch sets %s", dist.Params.CommunityTax, launchCommunityTax)
	}

	var em emissiontypes.GenesisState
	if err := cdc.UnmarshalJSON(state[emissiontypes.ModuleName], &em); err != nil {
		return fmt.Errorf("emission genesis: %w", err)
	}
	p := em.Params
	if err := p.Validate(); err != nil {
		return fmt.Errorf("emission.params: %w", err)
	}
	if len(p.ProjectAddresses) == 0 {
		return fmt.Errorf("emission.params.project_addresses is empty")
	}
	if !p.GovernanceOrZero().ProjectOnlyTally {
		return fmt.Errorf("emission.params.governance.project_only_tally is not set: external stake would vote")
	}
	g := p.ValidatorGateOrZero()
	if !g.Enabled || g.PublicDelegationOpen || g.ExternalValidatorsOpen || g.ExternalMaxBps == 0 {
		return fmt.Errorf("emission.params.validator_gate must be enabled, with public delegation and external validators closed and an external_max_bps above 0 (got %+v)", g)
	}

	project := make(map[string]bool, len(p.ProjectAddresses))
	for _, a := range p.ProjectAddresses {
		project[a] = true
	}
	for _, v := range st.Validators {
		bz, err := sdk.ValAddressFromBech32(v.OperatorAddress)
		if err != nil {
			return fmt.Errorf("staking.validators: %w", err)
		}
		if !project[sdk.AccAddress(bz).String()] {
			return fmt.Errorf("staking.validators holds %s, whose operator is not a project address: the staking genesis bypasses the validator gate", v.OperatorAddress)
		}
	}
	for _, d := range st.Delegations {
		if !project[d.DelegatorAddress] {
			return fmt.Errorf("staking.delegations holds a delegation of %s, not a project address: the staking genesis bypasses the validator gate", d.DelegatorAddress)
		}
	}

	emission := authtypes.NewModuleAddress(emissiontypes.ModuleName).String()
	withdraw := make(map[string]string, len(dist.DelegatorWithdrawInfos))
	for _, w := range dist.DelegatorWithdrawInfos {
		withdraw[w.DelegatorAddress] = w.WithdrawAddress
	}
	for _, a := range p.ProjectAddresses {
		if withdraw[a] != emission {
			return fmt.Errorf("distribution.delegator_withdraw_infos: project address %s withdraws to %q, not to the emission module account %s",
				a, withdraw[a], emission)
		}
	}
	return nil
}
