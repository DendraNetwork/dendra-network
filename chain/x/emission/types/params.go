package types

import (
	"fmt"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// NewParams creates a new Params instance.
func NewParams(reserveReleaseBps, workSplitBps, availSplitBps, workGateBps, epochBlocks uint64) Params {
	return Params{
		ReserveReleaseBps: reserveReleaseBps,
		WorkSplitBps:      workSplitBps,
		AvailSplitBps:     availSplitBps,
		WorkGateBps:       workGateBps,
		EpochBlocks:       epochBlocks,
	}
}

// DefaultEpochBlocks is the Reserve release period: one year at the target block interval.
//
// This number must exist exactly once. Written both here and in `keeper.EpochBlocks` with no link
// between the two, it could change in one place without the other. It is derived from
// `x/chaintime`: a block count that means "one year" says so in the way it is written. Its value is
// 365 x 86 400 / 5 = 6 307 200 since the target interval was aligned to 5 s at the mainnet genesis
// reset (31 536 000 at the 1 s it replaced). A genesis that sets `epoch_blocks` is not affected: the
// mainnet table sets 17 280.
const DefaultEpochBlocks uint64 = chaintime.Year / chaintime.TargetBlockSeconds

// DefaultParams returns the default set of parameters. reserve_release_bps=2200 (22 %) is
// applied once per epoch of DefaultEpochBlocks blocks, on a decreasing curve. That block count is
// about a year only under the block interval chaintime declares as a target; consensus does not
// guarantee it, so state this rate per epoch, the unit the chain counts, and name the assumed
// interval whenever a duration is converted to wall-clock time. An observable devnet overrides both
// through the genesis (emission.params) with a short epoch_blocks and a small reserve_release_bps.
func DefaultParams() Params {
	return NewParams(2200, 5000, 2000, 15000, DefaultEpochBlocks)
}

// Validate validates the set of params.
func (p Params) Validate() error {
	// Bound each term before adding so a wrapped sum cannot accept an invalid split.
	if p.WorkSplitBps > 10000 || p.AvailSplitBps > 10000 {
		return fmt.Errorf("work_split_bps and avail_split_bps must each be <= 10000")
	}
	if p.WorkSplitBps+p.AvailSplitBps > 10000 {
		return fmt.Errorf("work_split_bps + avail_split_bps > 10000 (security receives the remainder)")
	}
	if p.ReserveReleaseBps > 10000 {
		return fmt.Errorf("reserve_release_bps > 10000")
	}
	// Upper bound on `work_gate_bps`. In `EpochRelease` (emission.go),
	// `mulBps(nonRecDemand, WorkGateBps)` multiplies before dividing: a demand close to the supply
	// (about 10^13 udndr) times a work gate close to 2^64 overflows uint64 and yields an absurd work
	// subsidy cap. The cap is 100000 bps (10x). The bound is economic first: the work gate sits at 1.5x
	// (15000 bps), and beyond 10x a work-flow multiplier no longer makes anti-bubble sense; 10^13 x 10^5
	// = 10^18 still leaves about 18x of headroom under 2^64. `0` stays allowed: it means the work flow
	// is fully gated, a legitimate governance choice.
	if p.WorkGateBps > 100000 {
		return fmt.Errorf("work_gate_bps > 100000 (10x the 1.5x economic work gate; beyond that the multiplier is anti-bubble nonsense and risks overflowing the work subsidy)")
	}
	// Upper bound on `epoch_blocks`. Close to 2^64, `last + epochBlocks` overflowed, the comparison
	// inverted, and the epoch fired at every block: a proposal meaning "never emit again" produced
	// maximal emission instead. The cap is 2^32 blocks (about 681 years at the 5 s target interval); a
	// larger value is a typo.
	//
	// `0` is deliberately not refused here. The default genesis (`config.yml`, `GenesisState{}`) sets no
	// emission parameter at all, so everything is zero there, and refusing 0 at validation would panic
	// `InitGenesis` when a fresh chain starts. `0` means "not configured" and is treated at runtime as
	// emission disabled (see epoch.go), never as a fallback to the defaults.
	if p.EpochBlocks > 1<<32 {
		return fmt.Errorf("epoch_blocks > 2^32 (overflows the deadline computation and inverts the condition -> emission at every block)")
	}
	switch p.Model {
	case EmissionModel_EMISSION_MODEL_RESERVE_SPLIT, EmissionModel_EMISSION_MODEL_PRESENCE:
	default:
		return fmt.Errorf("model %d is not an emission model this binary runs", p.Model)
	}
	if err := validateProjectAddresses(p.ProjectAddresses); err != nil {
		return err
	}
	if g := p.Governance; g != nil && g.ProjectOnlyTally && len(p.ProjectAddresses) == 0 {
		// Nobody's vote would count, and no proposal could ever pass again, this one included.
		return fmt.Errorf("governance.project_only_tally needs at least one project address")
	}
	if g := p.ValidatorGate; g != nil && g.Enabled {
		if g.ExternalMaxBps > 3333 {
			return fmt.Errorf("validator_gate.external_max_bps = %d > 3333 (external validators must stay under a third of the stake)", g.ExternalMaxBps)
		}
		if g.ExternalValidatorsOpen && g.ExternalMaxBps == 0 {
			return fmt.Errorf("validator_gate.external_validators_open with external_max_bps = 0 admits validators that may bond nothing")
		}
		if len(p.ProjectAddresses) == 0 {
			return fmt.Errorf("validator_gate.enabled needs at least one project address (the project's validators are the ones it lets bond)")
		}
	}
	running := p.Model == EmissionModel_EMISSION_MODEL_PRESENCE
	if p.Presence == nil {
		if running {
			return fmt.Errorf("presence model selected with no presence parameters")
		}
		return nil
	}
	return p.Presence.validate(running)
}

// MaxProjectAddresses bounds the project's accounts, each of which is read at every presence epoch
// and on every delegation the validator gate checks.
const MaxProjectAddresses = 64

func validateProjectAddresses(addrs []string) error {
	if len(addrs) > MaxProjectAddresses {
		return fmt.Errorf("project_addresses holds %d accounts, more than %d", len(addrs), MaxProjectAddresses)
	}
	seen := make(map[string]bool, len(addrs))
	for _, a := range addrs {
		bz, err := sdk.AccAddressFromBech32(a)
		if err != nil {
			return fmt.Errorf("project_addresses: %q: %w", a, err)
		}
		if seen[string(bz)] {
			return fmt.Errorf("project_addresses lists %s twice", a)
		}
		seen[string(bz)] = true
	}
	return nil
}

// GovernanceOrZero is the governance parameters, or their zero value (every switch off).
func (p Params) GovernanceOrZero() GovernanceParams {
	if p.Governance == nil {
		return GovernanceParams{}
	}
	return *p.Governance
}

// ValidatorGateOrZero is the validator gate parameters, or their zero value (the gate off).
func (p Params) ValidatorGateOrZero() ValidatorGateParams {
	if p.ValidatorGate == nil {
		return ValidatorGateParams{}
	}
	return *p.ValidatorGate
}

// GPUPresencePaid says whether these params pay GPU presence: the presence model with gpu_enabled on.
func (p Params) GPUPresencePaid() bool {
	return p.Model == EmissionModel_EMISSION_MODEL_PRESENCE && p.PresenceOrZero().GpuEnabled
}

// PresenceOrZero is the presence parameters, or their zero value when the params carry none: every
// switch off, nothing paid.
func (p Params) PresenceOrZero() PresenceParams {
	if p.Presence == nil {
		return PresenceParams{}
	}
	return *p.Presence
}

// FactorOne is the presence decay factor at launch, in millionths.
const FactorOne uint64 = 1_000_000

// MaxPeriodsPerYear bounds the trailing year the brake reads, and with it the length of
// PresenceState.past_period_outflows.
const MaxPeriodsPerYear uint64 = 52

// validate bounds the presence parameters whichever model is selected, so that switching the model by
// governance never activates values that were never checked. The year of epochs is required only
// when the presence model runs: it divides every per-year quantity.
func (pp PresenceParams) validate(running bool) error {
	// A slice, not a map: the first field out of bounds is the one the error names, on every node.
	for _, f := range []struct {
		name string
		v    uint64
	}{
		{"delegator_rate_bps_per_year", pp.DelegatorRateBpsPerYear},
		{"decay_bps", pp.DecayBps},
		{"brake_threshold_bps", pp.BrakeThresholdBps},
		{"brake_decay_bps", pp.BrakeDecayBps},
		{"outflow_cap_bps_per_year", pp.OutflowCapBpsPerYear},
	} {
		if f.v > 10000 {
			return fmt.Errorf("presence.%s = %d > 10000", f.name, f.v)
		}
	}
	// Epoch 16: the judges' complement is a multiple of their fees, at most ten times them.
	if pp.JudgeComplementBps > 100000 {
		return fmt.Errorf("presence.judge_complement_bps = %d > 100000 (ten times the judges' fees)", pp.JudgeComplementBps)
	}
	if pp.FloorPpm > FactorOne {
		return fmt.Errorf("presence.floor_ppm = %d > %d (a floor above the launch rates)", pp.FloorPpm, FactorOne)
	}
	if pp.GpuEnabled && pp.GpuStakeCap == 0 {
		return fmt.Errorf("presence.gpu_enabled needs a gpu_stake_cap above 0 (the rate is scaled by stake / cap)")
	}
	// A brake that decays less than the ordinary decay would slow the decay when outflow is high.
	if pp.BrakeEnabled && pp.BrakeDecayBps < pp.DecayBps {
		return fmt.Errorf("presence.brake_decay_bps = %d < decay_bps = %d (the brake would slow the decay)", pp.BrakeDecayBps, pp.DecayBps)
	}
	if pp.PeriodsPerYear > MaxPeriodsPerYear {
		return fmt.Errorf("presence.periods_per_year = %d > %d", pp.PeriodsPerYear, MaxPeriodsPerYear)
	}
	if pp.PeriodEpochs > 1<<32 || pp.PeriodEpochs*pp.PeriodsPerYear > 1<<32 {
		return fmt.Errorf("presence: period_epochs x periods_per_year > 2^32 epochs")
	}
	if running && (pp.PeriodEpochs == 0 || pp.PeriodsPerYear == 0) {
		return fmt.Errorf("presence model selected with period_epochs = %d and periods_per_year = %d: both must be above 0, they define the year every per-year rate is divided by",
			pp.PeriodEpochs, pp.PeriodsPerYear)
	}
	return nil
}

// EpochsPerYear is the year every per-year presence quantity is divided by, counted in epochs.
func (pp PresenceParams) EpochsPerYear() uint64 { return pp.PeriodEpochs * pp.PeriodsPerYear }
