package keeper_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G122: the open phase welcomes a miner without stake for its whole length (R189: 30 days), not only for
// stake.newcomer_seconds (7 days). The launch schedule keeps open_phase.entry_stake_udndr at 0 until the
// phase ends, so the required stake (stake.go::requiredStake) is 0 for the whole phase and every miner meets
// it. A welcome read from it ended on day 8 for a miner without stake: no weight in the draw
// (stake.go::drawWeight), no job its stake covers (stake.go::coversJob), and OpenJob's guard
// (stake.go::nashCovered) lost it too. The welcome reads min_stake, the stake the phase waives
// (stake.go::openPhaseWelcomes), and the held pay (stake.go::heldPayShare, benched in held_pay_sites_test.go)
// and GPU presence (presence_source.go::GPUPresence, benched at the end of this file) read the same criterion.
//
// R273 and R275 since: the welcome lasts 60 days, and from day 30 the required stake rises in a straight line from
// the entry stake to min_stake at day 60 (stake.go::requiredStakeFor). The welcome compares the stake to the required
// stake of the moment (stake.go::welcomeWithheldFor), so a miner without stake keeps the whole welcome until the
// ramp starts, and a miner below min_stake keeps it for as long as its stake keeps up with the ramp.

// R189, mainnet genesis table (jobs.params of the mainnet genesis). Each value is checked against the table
// itself by stake_open_phase_welcome_table_test.go::TestWelcomeConstantsAreTheMainnetTable.
const (
	r189MinStake             uint64 = 20_000_000  // min_stake, R273 over R189
	r189VerificationMode     uint64 = 1           // verification_mode: optimistic
	r189AuditSampleBps       uint64 = 2000        // audit_sample_bps
	r189SlashLeakBps         uint64 = 8000        // slash_leak_bps
	r189DisputeWindow        uint64 = 10          // dispute_window
	r189DisputeBond          uint64 = 30_000_000  // dispute_bond
	r189CommitteeRevealDelay uint64 = 1           // committee_reveal_delay
	r189AuditResolveTimeout  uint64 = 240         // audit_resolve_timeout
	r189AuditMinQuorum       uint64 = 4           // audit_min_quorum
	r189HoldBps              uint64 = 10000       // hold_bps
	r189OpenPhaseEnabled     bool   = true        // open_phase.enabled
	r189EntryStake           uint64 = 0           // open_phase.entry_stake_udndr
	r189RampStartSeconds     int64  = 2_592_000   // open_phase ramp_start_time = genesis_time + this, R273
	r189WelcomeSeconds       int64  = 5_184_000   // open_phase ramp_end_time = end_time = genesis_time + this, R275
	r189HeldPayBps           uint64 = 5000        // open_phase.held_pay_bps
	r189HeldPaySeconds       uint64 = 1_209_600   // open_phase.held_pay_seconds
	r189HeldPayToStake       bool   = false       // open_phase.held_pay_to_stake, R273 over R189
	r189JuryMinStake         uint64 = 0           // open_phase.jury_min_stake_udndr, R273 over R189
	r189PresenceFloor        uint64 = 20_000_000  // open_phase.presence_floor_stake_udndr, R273 over R189
	r189NewcomerSeconds      int64  = 604_800     // stake.newcomer_seconds
	r189NewcomerMaxFee       uint64 = 1_000_000   // stake.newcomer_max_fee_udndr
	r189NewcomerAuditBps     uint64 = 10000       // stake.newcomer_audit_bps
	r189ZeroStakeDrawWeight  uint64 = 5_000_000   // stake.zero_stake_draw_weight_udndr
	r189DrawCap              uint64 = 200_000_000 // stake.draw_cap_udndr
	r189JuryCap              uint64 = 200_000_000 // stake.jury_cap_udndr
	r189JudgeMinStake        uint64 = 10_000_000  // stake.judge_min_stake_udndr, R273
	r189UnbondingSeconds     uint64 = 1_209_600   // stake.unbonding_seconds
	r189MaxUnbondingEntries  uint64 = 7           // stake.max_unbonding_entries
	// The audit rate and the jury G125 reads (welcome_cheat_g125_test.go::g125Params), from the same table.
	r189AuditAdaptive          uint64 = 6_000_000 // audit_adaptive
	r189AuditProbationJobs     uint64 = 0         // audit_probation_jobs
	r189AuditCommitteeDrawSize uint64 = 15        // audit_committee_draw_size
	r189JudgeMissedDrawsMax    uint64 = 3         // judge_missed_draws_max
	r189AuditUnwindBlocks      uint64 = 17_280    // audit_unwind_blocks
	// The registration cap and the card the registration bench of G125 reads, from the same table.
	r189RegistrationCapEnabled    bool   = true      // registration_cap.enabled
	r189RegistrationCapPerWindow  uint64 = 50        // registration_cap.cap_per_window
	r189RegistrationWindowSeconds uint64 = 86_400    // registration_cap.window_seconds
	r189CardMaxValiditySeconds    uint64 = 2_592_000 // card_proof.max_validity_seconds
	r189CardRequiredForDraw       bool   = false     // card_proof.required_for_draw
	r189CardRequiredForPresence   bool   = false     // card_proof.required_for_presence, R237 over R189
	r189CardRequiredForJury       bool   = false     // card_proof.required_for_jury
)

const (
	// welcomeGenesis is an arbitrary genesis_time G.
	welcomeGenesis int64 = 1_800_000_000
	welcomeDay     int64 = 86_400
	// welcomeHeight is the block height of every step: a job opened there freezes its pool at 40.
	welcomeHeight int64 = 41
)

// r189Params writes the R189 values over the fixture's params, with the open phase dated from welcomeGenesis.
func r189Params(t *testing.T, f *fixture) types.Params {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.MinStake = r189MinStake
	p.VerificationMode = r189VerificationMode
	p.AuditSampleBps = r189AuditSampleBps
	p.SlashLeakBps = r189SlashLeakBps
	// What verification_mode 1 requires beside them (Params.Validate), from the same table.
	p.DisputeWindow = r189DisputeWindow
	p.DisputeBond = r189DisputeBond
	p.CommitteeRevealDelay = r189CommitteeRevealDelay
	p.AuditResolveTimeout = r189AuditResolveTimeout
	p.AuditMinQuorum = r189AuditMinQuorum
	p.HoldBps = r189HoldBps
	start, end := welcomeGenesis+r189RampStartSeconds, welcomeGenesis+r189WelcomeSeconds
	p.OpenPhase = &types.OpenPhaseParams{
		Enabled:                 r189OpenPhaseEnabled,
		EntryStakeUdndr:         r189EntryStake,
		RampStartTime:           start,
		RampEndTime:             end,
		EndTime:                 end,
		HeldPayBps:              r189HeldPayBps,
		HeldPaySeconds:          r189HeldPaySeconds,
		HeldPayToStake:          r189HeldPayToStake,
		PresenceFloorStakeUdndr: r189PresenceFloor,
		JuryMinStakeUdndr:       r189JuryMinStake,
	}
	p.Stake = &types.StakeParams{
		DrawCapUdndr:             r189DrawCap,
		JuryCapUdndr:             r189JuryCap,
		JudgeMinStakeUdndr:       r189JudgeMinStake,
		UnbondingSeconds:         r189UnbondingSeconds,
		MaxUnbondingEntries:      r189MaxUnbondingEntries,
		ZeroStakeDrawWeightUdndr: r189ZeroStakeDrawWeight,
		NewcomerSeconds:          uint64(r189NewcomerSeconds),
		NewcomerMaxFeeUdndr:      r189NewcomerMaxFee,
		NewcomerAuditBps:         r189NewcomerAuditBps,
	}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return p
}

// welcomeAt moves the fixture to genesis_time + offset.
func welcomeAt(f *fixture, offset int64) { at(f, welcomeHeight, welcomeGenesis+offset) }

// welcomeMiner registers a miner at genesis_time, as CreateMiner dates it.
func welcomeMiner(t *testing.T, f *fixture, seed byte, stake uint64) types.Miner {
	t.Helper()
	m, _ := stakeMiner(t, f, seed, stake)
	require.NoError(t, f.keeper.MinerRegisteredTime.Set(f.ctx, m.MinerId, welcomeGenesis))
	return m
}

// welcomeStake writes a stored miner's stake, which OpenJob's guard and the draw read.
func welcomeStake(t *testing.T, f *fixture, m *types.Miner, stake uint64) {
	t.Helper()
	m.Stake = stake
	require.NoError(t, f.keeper.Miner.Set(f.ctx, m.MinerId, *m))
}

// welcomeJob stores an open job of this fee whose pool froze at 40, ready to be drawn.
func welcomeJob(t *testing.T, f *fixture, id string, fee uint64) {
	t.Helper()
	require.NoError(t, f.keeper.Job.Set(f.ctx, id, types.Job{JobId: id, Fee: fee, State: "open"}))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, id, 40))
}

// welcomeDrawn runs the live work draw of a job (committee.go::deriveCommitteeOrdered) for one seat.
func welcomeDrawn(t *testing.T, f *fixture, id string) []string {
	t.Helper()
	got, err := f.keeper.DeriveCommitteeForReview(f.ctx, id, 1)
	require.NoError(t, err)
	return got
}

// A miner without stake, past its newcomer week, is still welcomed on the last second before the ramp (R273:
// the required stake is the entry stake, 0, up to ramp_start_time included): drawn under the newcomer rules, at
// the entry weight, for jobs up to the cap, by the guard and by the draw. TestWelcomeWithoutStakeEndsWithTheRamp
// is the second after.
func TestWelcomeWithoutStakeLastsTheWholeOpenPhase(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	m := welcomeMiner(t, f, 1, 0)
	welcomeJob(t, f, "w", r189NewcomerMaxFee)
	for _, off := range []int64{r189NewcomerSeconds, 14 * welcomeDay, r189RampStartSeconds} {
		welcomeAt(f, off)
		msg := fmt.Sprintf("genesis_time + %d s", off)
		require.Equal(t, uint64(0), f.keeper.NewcomerAuditBpsForTest(f.ctx, m.MinerId), msg+": not a newcomer any more")
		require.True(t, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p), msg)
		require.Equal(t, r189ZeroStakeDrawWeight, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), msg)
		require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee), msg)
		require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee+1), msg)
		require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, r189NewcomerMaxFee), msg+": OpenJob's guard")
		require.Equal(t, []string{m.MinerId}, welcomeDrawn(t, f, "w"), msg+": the draw")
	}
}

// R273: from the second after ramp_start_time the required stake is above 0, so a miner without stake keeps the
// restrictions of the welcome and loses its privileges: no weight, no job, no draw. At day 33 the ramp asks 2 DNDR
// (20 DNDR x 3 / 30), below what a job of the cap asks on its own stake (5 000 001): a miner at that stake keeps the
// whole welcome, the entry weight and the cap, and one udndr below it loses both. At day 45 the ramp asks 10 DNDR.
func TestWelcomeWithoutStakeEndsWithTheRamp(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	m := welcomeMiner(t, f, 1, 0)
	welcomeJob(t, f, "w", r189NewcomerMaxFee)
	for _, off := range []int64{r189RampStartSeconds + 1, 45 * welcomeDay, r189WelcomeSeconds - 1} {
		welcomeAt(f, off)
		msg := fmt.Sprintf("genesis_time + %d s", off)
		require.NotZero(t, keeper.RequiredStakeForTest(p, welcomeGenesis+off), msg)
		require.True(t, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p), msg+": the restrictions stay")
		require.Equal(t, uint64(0), f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), msg)
		require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee), msg)
		require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, r189NewcomerMaxFee), msg+": OpenJob's guard")
		require.Empty(t, welcomeDrawn(t, f, "w"), msg+": the draw")
	}

	require.Equal(t, 10*dndr, keeper.RequiredStakeForTest(p, welcomeGenesis+45*welcomeDay))
	welcomeAt(f, 33*welcomeDay)
	ramp := keeper.RequiredStakeForTest(p, welcomeGenesis+33*welcomeDay)
	require.Equal(t, 2*dndr, ramp)
	welcomeStake(t, f, &m, ramp)
	require.Equal(t, r189ZeroStakeDrawWeight, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p))
	require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee))
	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, r189NewcomerMaxFee))
	require.Equal(t, []string{m.MinerId}, welcomeDrawn(t, f, "w"))
	welcomeStake(t, f, &m, ramp-1)
	require.Equal(t, ramp-1, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), "its own stake, not the entry weight")
	require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee))
	require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, r189NewcomerMaxFee))
	require.Empty(t, welcomeDrawn(t, f, "w"))
}

// At end_time the welcome ends by itself: without stake, no weight and no job; with min_stake, the
// deterrence guard on its own stake (nashMinStake of 1 DNDR is 5 000 001).
func TestWelcomeEndsWithTheOpenPhase(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	m := welcomeMiner(t, f, 1, 0)
	welcomeJob(t, f, "w", r189NewcomerMaxFee)
	require.Equal(t, uint64(5_000_001), keeper.NashMinStakeForTest(r189NewcomerMaxFee, p))
	for _, off := range []int64{r189WelcomeSeconds, r189WelcomeSeconds + 10*welcomeDay} {
		welcomeAt(f, off)
		msg := fmt.Sprintf("genesis_time + %d s", off)
		welcomeStake(t, f, &m, 0)
		require.False(t, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p), msg)
		require.Equal(t, uint64(0), f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), msg)
		require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee), msg)
		require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, r189NewcomerMaxFee), msg)
		require.Empty(t, welcomeDrawn(t, f, "w"), msg)

		welcomeStake(t, f, &m, r189MinStake)
		require.False(t, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p), msg)
		require.Equal(t, r189MinStake, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), msg)
		require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee), msg)
		require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, r189NewcomerMaxFee), msg)
		require.Equal(t, []string{m.MinerId}, welcomeDrawn(t, f, "w"), msg)
	}
}

// A newcomer keeps its own rule during the phase: the cap alone, whatever it staked. 200 DNDR would clear the
// deterrence guard far above the cap; the newcomer week is when an identity has not yet shown it works.
func TestWelcomeNewcomerKeepsTheCapWhateverItsStake(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	m := welcomeMiner(t, f, 1, 0)
	require.LessOrEqual(t, keeper.NashMinStakeForTest(39*dndr, p), 200*dndr)
	for _, off := range []int64{2 * welcomeDay, r189NewcomerSeconds - 1} {
		welcomeAt(f, off)
		require.Equal(t, r189NewcomerAuditBps, f.keeper.NewcomerAuditBpsForTest(f.ctx, m.MinerId))
		for _, stake := range []uint64{0, 3 * dndr, 20 * dndr, 200 * dndr} {
			m.Stake = stake
			msg := fmt.Sprintf("genesis_time + %d s, stake %d", off, stake)
			require.True(t, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p), msg)
			require.Equal(t, r189ZeroStakeDrawWeight, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), msg)
			require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee), msg)
			require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee+1), msg)
		}
	}
}

// The welcome is a floor, never a ceiling: a miner that staked below min_stake during the phase keeps every
// job its own stake covers. 15 DNDR, below the 20 DNDR of min_stake (R273), clears the guard up to 2.999999 DNDR
// (5 x fee + 1 at a 20 % audit and an 80 % slash), and not at 3.
func TestWelcomeKeepsWhatAStakeBelowMinStakeCovers(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	welcomeAt(f, 9*welcomeDay) // day 10
	m := welcomeMiner(t, f, 1, 15*dndr)
	require.Less(t, m.Stake, r189MinStake, "premise: below min_stake")
	require.Equal(t, uint64(0), f.keeper.NewcomerAuditBpsForTest(f.ctx, m.MinerId))
	require.Equal(t, 15*dndr-4, keeper.NashMinStakeForTest(3*dndr-1, p))
	require.Equal(t, 15*dndr+1, keeper.NashMinStakeForTest(3*dndr, p))
	require.Equal(t, 15*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p))
	require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, 3*dndr-1))
	require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, 3*dndr))
	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, 3*dndr-1))
	require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, 3*dndr))
	welcomeJob(t, f, "big", 3*dndr-1)
	require.Equal(t, []string{m.MinerId}, welcomeDrawn(t, f, "big"))
}

// A stake too small for the guard on a job of 1 DNDR (3 DNDR against 5 000 001) gets the welcome: the entry
// weight and the jobs up to the cap.
func TestWelcomeSmallStakeTakesTheWelcomedJobs(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	welcomeAt(f, 9*welcomeDay) // day 10
	m := welcomeMiner(t, f, 1, 3*dndr)
	require.Equal(t, uint64(0), f.keeper.NewcomerAuditBpsForTest(f.ctx, m.MinerId))
	require.True(t, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p))
	require.Equal(t, r189ZeroStakeDrawWeight, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p))
	require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee))
	require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee+1))
	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, r189NewcomerMaxFee))
	welcomeJob(t, f, "one", r189NewcomerMaxFee)
	require.Equal(t, []string{m.MinerId}, welcomeDrawn(t, f, "one"))
}

// R171 under the welcome: the cap bounds the fees of every job the miner holds open, this one included.
func TestWelcomeCapCountsTheOpenJobs(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	welcomeAt(f, 9*welcomeDay) // day 10
	m := welcomeMiner(t, f, 1, 0)
	welcomeJob(t, f, "held", 600_000)
	f.keeper.AnchorWorkCommitteeForTest(f.ctx, "held")
	raw, err := f.keeper.WorkCommitteeRawForTest(f.ctx, "held")
	require.NoError(t, err)
	require.Equal(t, m.MinerId, raw, "the welcome draws it for a job under the cap")
	welcomeJob(t, f, "next", 400_000)
	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, 400_000), "600 000 open + 400 000 is the cap")
	require.Equal(t, []string{m.MinerId}, welcomeDrawn(t, f, "next"))

	welcomeJob(t, f, "held", 600_001)
	require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, 400_000), "600 001 open + 400 000 passes the cap")
	require.Empty(t, welcomeDrawn(t, f, "next"))
}

// The welcome ends at min_stake, not above it, and reaching min_stake loses nothing. On the R189 values the
// boundary shows on the rule itself: 20 DNDR (R273) weighs more than the entry weight and covers the cap. The behaviour
// shows on the lowest min_stake Params.Validate accepts at the R189 rates and cap, the stake a job of the cap asks
// (5 000 001), with the entry weight raised to it, so that both bounds of types/params_stake.go::validateEpoch16
// are tight: just below min_stake the entry weight and the cap, at it its own stake, which weighs as much and covers
// the cap, and just above at least as much. The set this bench once ran on, a min_stake of 2 DNDR where 2 DNDR
// weighed 2 DNDR and 2 DNDR - 1 weighed 5 DNDR, is refused.
func TestWelcomeStopsAtMinStake(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	welcomeAt(f, 9*welcomeDay) // day 10
	m := welcomeMiner(t, f, 1, r189MinStake-1)
	require.True(t, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p))
	m.Stake = r189MinStake
	require.False(t, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p))

	old := p
	op, sp := *p.OpenPhase, *p.Stake
	old.OpenPhase, old.Stake = &op, &sp
	old.MinStake = 2 * dndr
	old.OpenPhase.PresenceFloorStakeUdndr, old.OpenPhase.JuryMinStakeUdndr = 2*dndr, 2*dndr
	old.Stake.JudgeMinStakeUdndr = 0 // the judge's own minimum, off, so that min_stake alone is refused
	require.ErrorContains(t, keeper.ValidateButForTheMode(old), "min_stake 2000000 < stake.zero_stake_draw_weight_udndr 5000000")

	low := keeper.NashMinStakeForTest(r189NewcomerMaxFee, p)
	require.Equal(t, uint64(5_000_001), low)
	p.MinStake = low
	p.OpenPhase.PresenceFloorStakeUdndr, p.OpenPhase.JuryMinStakeUdndr = low, low
	p.Stake.ZeroStakeDrawWeightUdndr = low
	p.Stake.JudgeMinStakeUdndr = low // at or below min_stake, at or above the entry weight (validateEpoch16)
	keeper.RequireValidButForTheMode(t, p)
	// Exact values, so that each step is at least the one before: the weight never drops, and the jobs covered
	// just below (the cap, not one udndr more) are still covered at and above min_stake.
	for _, c := range []struct {
		name       string
		stake      uint64
		restricted bool
		weight     uint64
	}{
		{"below min_stake: the entry weight and the cap", low - 1, true, low},
		{"at min_stake: its own stake", low, false, low},
		{"above min_stake: its own stake", low + 1, false, low + 1},
	} {
		m.Stake = c.stake
		require.Equal(t, c.restricted, f.keeper.RestrictedMinerForTest(f.ctx, m.MinerId, m, p), c.name)
		require.Equal(t, c.weight, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), c.name)
		require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee), c.name)
		require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, r189NewcomerMaxFee+1), c.name)
	}
}

// The correction G122 did not take, measured: an entry stake of 1 udndr would make the required stake 1 until
// the ramp starts, and CreateMiner refuses a miner without stake (msg_server_miner.go::CreateMiner reads
// stake.go::requiredStake), which is the whole point of the phase.
func TestWelcomeEntryStakeOfOneRefusesAMinerWithoutStake(t *testing.T) {
	f := initFixture(t)
	p := r189Params(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	welcomeAt(f, welcomeDay)
	_, err := lateMinerErr(t, f, srv, 1, 0)
	require.NoError(t, err, "R189, entry stake 0: a miner without stake registers")

	p.OpenPhase.EntryStakeUdndr = 1
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	require.Equal(t, uint64(1), keeper.RequiredStakeForTest(p, welcomeGenesis+welcomeDay))
	require.Equal(t, uint64(1), keeper.RequiredStakeForTest(p, welcomeGenesis+r189RampStartSeconds))
	_, err = lateMinerErr(t, f, srv, 40, 0)
	require.ErrorContains(t, err, "stake 0 < required stake 1")
	_, err = lateMinerErr(t, f, srv, 80, 1)
	require.NoError(t, err)
}

// welcomePresenceCase is a miner of a GPU presence window: the stake it holds when the window closes and its
// low-water mark over the window.
type welcomePresenceCase struct {
	name        string
	stake, mark uint64
}

// welcomePresence registers each case with its mark over the window (1, 100] and a commit in it, on the R189
// params with open_phase.presence_floor_stake_udndr at floor, and closes the window at genesis_time + offset
// (presence_source.go::GPUPresence). It returns the own stake each case counts for, by name; a case that earns
// nothing is absent.
func welcomePresence(t *testing.T, offset int64, floor uint64, cases []welcomePresenceCase) map[string]uint64 {
	t.Helper()
	f := initFixture(t)
	p := r189Params(t, f)
	p.OpenPhase.PresenceFloorStakeUdndr = floor
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	at(f, 1, welcomeGenesis)
	names := map[string]string{}
	for i, c := range cases {
		m, addr := stakeMiner(t, f, byte(1+40*i), c.stake)
		require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: 1, Low: c.mark}))
		require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 50))
		names[addr.String()] = c.name
	}
	at(f, 100, welcomeGenesis+offset)
	got := map[string]uint64{}
	for addr, own := range presenceOf(t, f, 1, 100) {
		name, ok := names[addr]
		require.Truef(t, ok, "presence paid %s, which no case registered", addr)
		got[name] = own
	}
	return got
}

// welcomePresenceCases are the miners of the presence benches: without stake, below min_stake, below it by
// the mark alone (it withdrew in the window and staked again), at min_stake, and above it.
var welcomePresenceCases = []welcomePresenceCase{
	{"none", 0, 0},
	{"small", 3 * dndr, 3 * dndr},
	{"refilled", 40 * dndr, 3 * dndr},
	{"full", r189MinStake, r189MinStake},
	{"big", 50 * dndr, 50 * dndr},
}

// G122 for GPU presence: during the open phase a miner whose stake that counts, its mark bounded by its
// stake, is below min_stake counts for open_phase.presence_floor_stake_udndr whatever it staked, for the
// whole phase. The required stake is 0 on the launch schedule, so a welcome read from it would pay a miner
// without stake nothing; and the mark is judged, not the stake held at the close.
func TestWelcomePresenceCountsTheFloorForTheWholeOpenPhase(t *testing.T) {
	for _, off := range []int64{9 * welcomeDay, r189RampStartSeconds} {
		got := welcomePresence(t, off, r189PresenceFloor, welcomePresenceCases)
		require.Equal(t, map[string]uint64{
			"none": r189PresenceFloor, "small": r189PresenceFloor, "refilled": r189PresenceFloor,
			"full": r189MinStake, "big": 50 * dndr,
		}, got, "genesis_time + %d s", off)
	}
}

// R273 for GPU presence: during the ramp the stake that counts must reach the required stake of the moment. At
// day 45 the ramp asks 10 DNDR (20 DNDR x 15 / 30): a mark of 12 DNDR still counts for the floor, a mark of 3 DNDR
// or none counts for nothing, whatever the stake held at the close.
func TestWelcomePresenceFollowsTheRamp(t *testing.T) {
	cases := append([]welcomePresenceCase{{"keeps up", 12 * dndr, 12 * dndr}}, welcomePresenceCases...)
	got := welcomePresence(t, 45*welcomeDay, r189PresenceFloor, cases)
	require.Equal(t, map[string]uint64{
		"keeps up": r189PresenceFloor, "full": r189MinStake, "big": 50 * dndr,
	}, got)
}

// At end_time the welcome of GPU presence ends by itself: a mark below min_stake earns nothing, since the
// required stake is min_stake from then on.
func TestWelcomePresenceEndsWithTheOpenPhase(t *testing.T) {
	for _, off := range []int64{r189WelcomeSeconds, r189WelcomeSeconds + 10*welcomeDay} {
		got := welcomePresence(t, off, r189PresenceFloor, welcomePresenceCases)
		require.Equal(t, map[string]uint64{"full": r189MinStake, "big": 50 * dndr}, got, "genesis_time + %d s", off)
	}
}

// The welcome of GPU presence ends at min_stake, not above it. With the R189 values the floor is min_stake
// itself, so the boundary shows with a floor below it.
func TestWelcomePresenceStopsAtMinStake(t *testing.T) {
	got := welcomePresence(t, 9*welcomeDay, 10*dndr, []welcomePresenceCase{
		{"below", r189MinStake - 1, r189MinStake - 1},
		{"at", r189MinStake, r189MinStake},
	})
	require.Equal(t, map[string]uint64{"below": 10 * dndr, "at": r189MinStake}, got)
}
