package types_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G122: the open phase's welcome ends at min_stake (keeper/stake.go::openPhaseWelcomes). Below it a miner weighs at
// least stake.zero_stake_draw_weight_udndr in the work draw (keeper/stake.go::drawWeight) and, in optimistic mode,
// takes the jobs up to stake.newcomer_max_fee_udndr over the jobs it holds open, or the jobs its own stake covers
// (keeper/stake.go::coversJob); at min_stake it weighs its own stake and takes only the jobs that stake covers.
// Params.Validate refuses, with the phase on, the two parameter sets where topping a stake up to min_stake would
// lose weight or jobs: a min_stake below the entry weight, and in optimistic mode a min_stake below the stake that
// covers a job of the cap (params_stake.go::NashMinStake).

// welcomeOn is optimistic mode with the open phase on, on the values of the mainnet table: min_stake 30 DNDR, the
// entry weight 5 DNDR, the cap 1 DNDR, a 20 % audit and an 80 % slash, where a job of the cap asks an own stake of
// 5 000 001 (5 x fee + 1).
func welcomeOn() types.Params {
	p := mode1Coherent()
	p.AuditSampleBps, p.SlashLeakBps = 2000, 8000
	p.MinStake = 30_000_000
	st := *p.Stake
	st.ZeroStakeDrawWeightUdndr = 5_000_000
	st.NewcomerMaxFeeUdndr = 1_000_000
	p.Stake = &st
	end := int64(1_800_000_000)
	p.OpenPhase = &types.OpenPhaseParams{Enabled: true, RampStartTime: end, RampEndTime: end, EndTime: end}
	return p
}

func TestWelcomeReferenceIsAccepted(t *testing.T) {
	require.NoError(t, welcomeOn().Validate(),
		"the reference set must pass, otherwise the cases below would go red for the wrong reason")
}

// The weight: a min_stake at the entry weight is accepted and one below it refused, since a miner at min_stake
// weighs its own stake and one just below weighs the entry weight. The phase off welcomes nobody, so nothing is
// refused then. The redundant mode, where the rule was once checked too, is refused itself (G160).
func TestOpenPhaseRefusesMinStakeBelowTheEntryWeight(t *testing.T) {
	{
		p := welcomeOn()
		p.Stake.NewcomerMaxFeeUdndr = 500_000 // a job of the cap asks 2 500 001: only the weight binds
		msg := fmt.Sprintf("verification_mode %d", p.VerificationMode)

		p.MinStake = 5_000_000
		require.NoError(t, p.Validate(), msg+": min_stake at the entry weight")
		p.MinStake = 4_999_999
		require.ErrorContains(t, p.Validate(), "min_stake 4999999 < stake.zero_stake_draw_weight_udndr 5000000", msg)
		p.OpenPhase.Enabled = false
		require.NoError(t, p.Validate(), msg+": the phase off")
		requireRedundantRefused(t, p)
	}

	// The set keeper/stake_open_phase_welcome_test.go::TestWelcomeStopsAtMinStake once ran on: min_stake 2 DNDR,
	// where a stake of 2 DNDR weighed 2 DNDR and one of 2 DNDR - 1 weighed 5 DNDR.
	p := welcomeOn()
	p.MinStake = 2_000_000
	require.ErrorContains(t, p.Validate(), "min_stake 2000000 < stake.zero_stake_draw_weight_udndr 5000000")
}

// The cover, in optimistic mode: a min_stake at the stake a job of the cap asks is accepted and one below it
// refused, since a miner at min_stake has only its own stake to cover a job of the cap that one just below takes
// under the cap. The phase off welcomes nobody: nothing is refused then. The redundant mode, where the deterrence
// guard was dormant, is refused itself (G160).
func TestOpenPhaseRefusesMinStakeThatDoesNotCoverTheCap(t *testing.T) {
	p := welcomeOn()
	p.Stake.ZeroStakeDrawWeightUdndr = 1_000_000 // only the cover binds

	p.MinStake = 5_000_001
	require.NoError(t, p.Validate(), "min_stake covers a job of the cap")
	p.MinStake = 5_000_000
	err := p.Validate()
	require.ErrorContains(t, err, "min_stake 5000000 < 5000001")
	require.ErrorContains(t, err, "stake.newcomer_max_fee_udndr 1000000")

	requireRedundantRefused(t, p)
	p.OpenPhase.Enabled = false
	require.NoError(t, p.Validate(), "the phase off")

	// At another rate the mode accepts, the bound moves with the guard: a 10 % audit asks 11.25 x fee + 1.
	p = welcomeOn()
	p.AuditSampleBps = 1000
	p.MinStake = 11_250_001
	require.NoError(t, p.Validate(), "a 10 percent audit: min_stake covers a job of the cap")
	p.MinStake = 11_250_000
	require.ErrorContains(t, p.Validate(), "min_stake 11250000 < 11250001")

	// A cap no stake covers (its guard does not fit 64 bits) refuses the phase in optimistic mode.
	p = welcomeOn()
	p.Stake.NewcomerMaxFeeUdndr = math.MaxUint64
	p.MinStake = math.MaxUint64 - 1
	require.ErrorContains(t, p.Validate(), "stake.newcomer_max_fee_udndr 18446744073709551615")
}
