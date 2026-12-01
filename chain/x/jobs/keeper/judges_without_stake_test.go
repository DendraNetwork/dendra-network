package keeper_test

import (
	"fmt"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Benches of R272 and R273: judges without stake during the welcome, their random
// draw, the held share of their seat pay, the judge's own minimum and the required stake of each role.
// The schedule is the mainnet's: welcome and ramp end at day 60 (R275), the ramp starts at day 30, min_stake 20
// DNDR, a judge alone 10 DNDR, the entry weight 5 DNDR, half of a welcomed identity's pay held for 14 days.

const (
	jcGenesis = int64(1_700_000_000)
	jcDay     = int64(86_400)
)

func jcAt(f *fixture, day int64) { at(f, 10+day, jcGenesis+day*jcDay) }

// jcParams writes the mainnet's stake schedule over the fixture's params, the registration cap off (the
// welcome then admits everyone below the minimum; jcSybils turns it on).
func jcParams(t *testing.T, f *fixture) types.Params {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	jcSchedule(&p)
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return p
}

func jcSchedule(p *types.Params) {
	p.MinStake = 20 * dndr
	st := p.StakeOrZero()
	st.JudgeMinStakeUdndr = 10 * dndr
	st.ZeroStakeDrawWeightUdndr = 5 * dndr
	p.Stake = &st
	p.OpenPhase = &types.OpenPhaseParams{
		Enabled: true, EntryStakeUdndr: 0,
		RampStartTime: jcGenesis + 30*jcDay, RampEndTime: jcGenesis + 60*jcDay, EndTime: jcGenesis + 60*jcDay,
		HeldPayBps: 5000, HeldPaySeconds: 1_209_600,
	}
	p.RegistrationCap = nil
}

// (1) During the welcome a juror without stake weighs the entry weight, on the draw, at its seating and in
// the tally; a conviction takes it away, and after the welcome a juror below the judge's minimum is not drawn.
func TestJudgesWithoutStakeZeroStakeJurorWeighsTheEntryWeight(t *testing.T) {
	f := initFixture(t)
	jcParams(t, f)
	jcAt(f, 1)
	m, _ := stakeMiner(t, f, 1, 0)

	got := f.keeper.AppendJurorForTest(f.ctx, nil, m.MinerId, m)
	require.Len(t, got, 1, "a judge without stake is a candidate during the welcome")
	require.Equal(t, 5*dndr, got[0].Stake, "it weighs the entry weight")
	require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "j", m.MinerId))
	require.Equal(t, 5*dndr, f.keeper.SeatWeightForTest(f.ctx, "j", m.MinerId, 0), "and so at its seating and in the tally")

	// A juror at 3 DNDR weighs the entry weight too; one at the judge's minimum weighs its own stake.
	low, _ := stakeMiner(t, f, 40, 3*dndr)
	require.Equal(t, 5*dndr, f.keeper.AppendJurorForTest(f.ctx, nil, low.MinerId, low)[0].Stake)
	at10, _ := stakeMiner(t, f, 80, 10*dndr)
	require.Equal(t, 10*dndr, f.keeper.AppendJurorForTest(f.ctx, nil, at10.MinerId, at10)[0].Stake)

	// A cheating conviction withdraws the welcome: the juror weighs its own stake, 0, and is no candidate.
	require.NoError(t, f.keeper.WelcomeRevoked.Set(f.ctx, collections.Join(m.MinerId, "job-x")))
	require.Empty(t, f.keeper.AppendJurorForTest(f.ctx, nil, m.MinerId, m), "a juror of no weight is not drawn")
	require.Equal(t, uint64(0), f.keeper.SeatWeightForTest(f.ctx, "j", m.MinerId, 0), "the live weight bounds the fixed one")

	// After the welcome the judge's minimum applies.
	jcAt(f, 60)
	require.Empty(t, f.keeper.AppendJurorForTest(f.ctx, nil, low.MinerId, low), "3 DNDR < 10 DNDR after the welcome")
	require.Equal(t, 10*dndr, f.keeper.AppendJurorForTest(f.ctx, nil, at10.MinerId, at10)[0].Stake)
}

// (2) A jury of judges without stake concludes: it convicts a cheater and clears an honest primary.
func TestJudgesWithoutStakeZeroStakeJuryConcludes(t *testing.T) {
	for _, tc := range []struct {
		vote    string
		cheated bool
	}{{"0", true}, {"1", false}} {
		f := initFixture(t)
		jcParams(t, f)
		jcAt(f, 1)
		var ids []string
		for i := 0; i < 5; i++ {
			m, _ := stakeMiner(t, f, byte(1+i*30), 0)
			ids = append(ids, m.MinerId)
		}
		require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "j", strings.Join(ids, ",")))
		for _, id := range ids {
			require.NoError(t, f.keeper.Commit.Set(f.ctx, "j__verdict__"+id, types.Commit{ResultCommit: tc.vote}))
		}
		cheated, valid := f.keeper.AuditVerdictTallyForTest(f.ctx, "j", "primary")
		require.Equal(t, tc.cheated, cheated, "vote %s", tc.vote)
		require.Equal(t, !tc.cheated, valid, "vote %s", tc.vote)
	}
}

// (2b) A jury of judges without stake seated at ramp_start_time keeps the weight fixed at its seating until it
// ends: one block later the ramp asks a judge for more than 0, and at the phase's end for the judge's minimum,
// yet each seat still weighs the entry weight and the jury still concludes. A conviction still lowers the seat
// to its own stake, and a stake added after the draw does not raise it above the fixed weight.
func TestJudgesWithoutStakeSeatKeepsItsWeightAcrossTheRamp(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	at(f, 40, jcGenesis+30*jcDay)
	var ids []string
	for i := 0; i < 5; i++ {
		m, _ := stakeMiner(t, f, byte(1+i*30), 0)
		ids = append(ids, m.MinerId)
	}
	require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "j", strings.Join(ids, ",")))
	for _, id := range ids {
		require.NoError(t, f.keeper.Commit.Set(f.ctx, "j__verdict__"+id, types.Commit{ResultCommit: "0"}))
	}
	entry := p.Stake.ZeroStakeDrawWeightUdndr
	for _, step := range []struct {
		name string
		h    int64
		unix int64
	}{
		{"at ramp_start_time", 40, jcGenesis + 30*jcDay},
		{"one block later", 41, jcGenesis + 30*jcDay + 5},
		{"mid-ramp", 42, jcGenesis + 45*jcDay},
		{"after the phase", 43, jcGenesis + 61*jcDay},
	} {
		at(f, step.h, step.unix)
		cheated, valid := f.keeper.AuditVerdictTallyForTest(f.ctx, "j", "primary")
		require.True(t, cheated, step.name)
		require.False(t, valid, step.name)
		for _, id := range ids {
			require.Equal(t, entry, f.keeper.SeatWeightForTest(f.ctx, "j", id, 0), "%s: seat %s", step.name, id)
		}
		require.Equal(t, entry, f.keeper.SeatWeightForTest(f.ctx, "j", ids[0], 9*dndr), "%s: a stake added after the draw", step.name)
	}

	m, err := f.keeper.Miner.Get(f.ctx, ids[0])
	require.NoError(t, err)
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &m, nil, p.SlashLeakBps))
	require.Zero(t, f.keeper.SeatWeightForTest(f.ctx, "j", ids[0], 0), "a conviction lowers the seat to its own stake")
	require.Equal(t, entry, f.keeper.SeatWeightForTest(f.ctx, "j", ids[1], 0), "the other seats keep theirs")

	// A judge seated at its own stake, at or above the judge's minimum, gets nothing from the welcome: after the
	// phase a slash to 3 DNDR lowers its seat to 3 DNDR.
	staked, _ := stakeMiner(t, f, 200, 12*dndr)
	require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "k", staked.MinerId))
	require.Equal(t, 12*dndr, f.keeper.SeatWeightForTest(f.ctx, "k", staked.MinerId, 12*dndr))
	require.Equal(t, 3*dndr, f.keeper.SeatWeightForTest(f.ctx, "k", staked.MinerId, 3*dndr), "a slashed judge weighs its own stake")
}

// (2c) The welcome a seat keeps follows the welcome's own withholding, not the block time alone: with the
// registration cap on, an identity seated on the strength of its creator's card loses the entry weight once the
// card expires, as its live weight does (welcomeAdmitted). A vote that turns the open phase off during a jury does
// not take the weight fixed at the seating.
func TestJudgesWithoutStakeSeatWelcomeFollowsTheAdmission(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	p.RegistrationCap = &types.RegistrationCapParams{Enabled: true, CapPerWindow: 50, WindowSeconds: 86_400}
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	jcAt(f, 1)
	entry := p.Stake.ZeroStakeDrawWeightUdndr
	carded, _ := stakeMiner(t, f, 1, 0)
	require.NoError(t, f.keeper.AddressCard.Set(f.ctx, carded.Creator, types.AddressCard{ExpiresAt: jcGenesis + 10*jcDay}))
	marked, _ := stakeMiner(t, f, 60, 0)
	require.NoError(t, f.keeper.WelcomeAdmitted.Set(f.ctx, marked.MinerId))
	require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "j", carded.MinerId+","+marked.MinerId))
	require.Equal(t, entry, f.keeper.SeatWeightForTest(f.ctx, "j", carded.MinerId, 0), "seated on its card")
	require.Equal(t, entry, f.keeper.SeatWeightForTest(f.ctx, "j", marked.MinerId, 0), "seated on its mark")

	jcAt(f, 11)
	require.Zero(t, f.keeper.SeatWeightForTest(f.ctx, "j", carded.MinerId, 0), "the card expired: its own stake")
	require.Equal(t, entry, f.keeper.SeatWeightForTest(f.ctx, "j", marked.MinerId, 0))

	p.OpenPhase.Enabled = false
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	require.Equal(t, entry, f.keeper.SeatWeightForTest(f.ctx, "j", marked.MinerId, 0), "the phase turned off during the jury")
}

// (3) Jurors without stake are drawn at random from the seed, not by their id.
func TestJudgesWithoutStakeZeroStakeDrawIsRandom(t *testing.T) {
	f := initFixture(t)
	jcParams(t, f)
	jcAt(f, 1)
	var cands []keeper.MinerWeightForTest
	for i := 0; i < 20; i++ {
		m, _ := stakeMiner(t, f, byte(1+i*12), 0)
		cands = f.keeper.AppendJurorForTest(f.ctx, cands, m.MinerId, m)
	}
	require.Len(t, cands, 20)
	juries, seated := map[string]bool{}, map[string]int{}
	for s := 0; s < 200; s++ {
		got := keeper.DrawJuryForTest(fmt.Sprintf("seed-%d", s), "job", cands, 5)
		require.Len(t, got, 5)
		juries[strings.Join(got, ",")] = true
		for _, id := range got {
			seated[id]++
		}
	}
	require.Greater(t, len(juries), 100, "the seed decides the jury")
	require.Len(t, seated, 20, "every candidate sits at least once")

	// The order itself, at weight 0 (outside the welcome nobody of weight 0 is a candidate, but the order is
	// defined there too): by the seed's hash, not by id.
	zeros := make([]keeper.MinerWeightForTest, len(cands))
	for i, c := range cands {
		zeros[i] = keeper.MinerWeightForTest{ID: c.ID}
	}
	firsts := map[string]bool{}
	for s := 0; s < 50; s++ {
		firsts[keeper.DrawJuryForTest(fmt.Sprintf("seed-%d", s), "job", zeros, 1)[0]] = true
	}
	require.Greater(t, len(firsts), 5, "at weight 0 the first seat changes with the seed")
}

// (4) Identities without stake, made for free by one party, on juries of fifteen. What the bench proves: the
// welcome weighs each of them at the entry weight and no more, so one sits exactly as often as an honest judge
// without stake, and a judge staked above the entry weight sits more often and weighs more in the tally. What
// it does not prove is a bound: the party takes a verdict of its choice (10 seats of 15 and a weight majority,
// antievasion.go::auditSlashDecision) in a few juries once its identities hold half the weight of the pool,
// in three of four with 300 of them beside 30 honest judges, and in nearly all with 1500. The bench pins that
// limit, written in the chantier's fiche (capture of a jury by free identities, an owner's decision), so a
// change to it shows here.
func TestJudgesWithoutStakeSybilsAreDrawnOnTheirWeight(t *testing.T) {
	f := initFixture(t)
	jcParams(t, f)
	jcAt(f, 10)
	weightOf := func(seed byte, stake uint64) uint64 {
		m, _ := stakeMiner(t, f, seed, stake)
		got := f.keeper.AppendJurorForTest(f.ctx, nil, m.MinerId, m)
		require.Len(t, got, 1)
		return got[0].Stake
	}
	free, at20, at200 := weightOf(1, 0), weightOf(60, 20*dndr), weightOf(120, 200*dndr)
	require.Equal(t, 5*dndr, free)
	require.Equal(t, 20*dndr, at20)
	require.Greater(t, at200, at20)

	const seeds = 1000
	type result struct{ capture, perSybil, perFree, perStaked float64 }
	draw := func(sybils, honestFree, honestStaked int, stakedWeight uint64) result {
		var cands []keeper.MinerWeightForTest
		class := map[string]int{}
		add := func(prefix string, n int, w uint64, c int) {
			for i := 0; i < n; i++ {
				id := fmt.Sprintf("%s-%d", prefix, i)
				cands = append(cands, keeper.MinerWeightForTest{ID: id, Stake: w})
				class[id] = c
			}
		}
		add("syb", sybils, free, 0)
		add("free", honestFree, free, 1)
		add("staked", honestStaked, stakedWeight, 2)
		weight := map[string]uint64{}
		for _, c := range cands {
			weight[c.ID] = c.Stake
		}
		var r result
		var seats [3]int
		for s := 0; s < seeds; s++ {
			got := keeper.DrawJuryForTest(fmt.Sprintf("seed-%d", s), "job", cands, 15)
			require.Len(t, got, 15)
			var sw, all uint64
			n := 0
			for _, id := range got {
				all += weight[id]
				seats[class[id]]++
				if class[id] == 0 {
					sw += weight[id]
					n++
				}
			}
			if n >= 10 && 2*sw > all {
				r.capture++
			}
		}
		r.capture /= seeds
		r.perSybil = float64(seats[0]) / float64(seeds*max(sybils, 1))
		r.perFree = float64(seats[1]) / float64(seeds*max(honestFree, 1))
		r.perStaked = float64(seats[2]) / float64(seeds*max(honestStaked, 1))
		return r
	}

	// Half the weight of the pool: 60 free identities beside 20 honest judges without stake and 10 at 20 DNDR.
	half := draw(60, 20, 10, at20)
	t.Logf("60 sybils, half the weight: verdict of their choice %.1f%%, seats per identity: sybil %.3f, honest free %.3f, staked %.3f",
		100*half.capture, half.perSybil, half.perFree, half.perStaked)
	require.InEpsilon(t, half.perFree, half.perSybil, 0.1, "a free identity sits as often as an honest judge without stake")
	require.Greater(t, half.perStaked, 2*half.perFree, "a judge at 20 DNDR sits more often than one without stake")
	require.Greater(t, half.capture, 0.0, "with half the weight the party takes some verdicts: the bench can see a capture")
	require.Less(t, half.capture, 0.5)

	// The same party against judges staked at 200 DNDR takes fewer verdicts.
	heavy := draw(60, 20, 10, at200)
	t.Logf("60 sybils, against judges at 200 DNDR: verdict of their choice %.1f%%", 100*heavy.capture)
	require.Less(t, heavy.capture, half.capture)

	// More identities, more verdicts, until the party takes nearly every jury.
	prev := -1.0
	for _, n := range []int{15, 60, 300, 1500} {
		r := draw(n, 20, 10, at20)
		t.Logf("%4d sybils: verdict of their choice %.1f%%", n, 100*r.capture)
		require.GreaterOrEqual(t, r.capture, prev, "%d sybils", n)
		prev = r.capture
	}
	require.Greater(t, prev, 0.9, "1500 free identities take nearly every jury: the limit is not solved")
}

// (5) Half of a welcomed judge's seat pay is held, on the minimum of the identity's role read by its use
// (R272 6): an identity the work draw can take (its stake reaches the miner's required stake of the moment) works
// and judges, and is held below min_stake, 20 DNDR; one it cannot take judges alone, and is held below the judge's
// minimum, 10 DNDR. Nobody is held after the welcome.
func TestJudgesWithoutStakeJudgeHeldShare(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	day1, day55 := jcGenesis+jcDay, jcGenesis+55*jcDay
	require.Equal(t, 50*dndr/3, keeper.RequiredStakeForTest(p, day55), "day 55: the work asks 16.67 DNDR")
	for _, tc := range []struct {
		name  string
		stake uint64
		now   int64
		held  uint64
	}{
		{"day 1, without stake", 0, day1, 500},
		{"day 1, 15 DNDR: the work draw takes it, it works and judges", 15 * dndr, day1, 500},
		{"day 1, 20 DNDR: at min_stake", 20 * dndr, day1, 0},
		{"day 55, 15 DNDR: under the work's required stake, a judge alone at its minimum", 15 * dndr, day55, 0},
		{"day 55, 9 DNDR: a judge alone under its minimum", 9 * dndr, day55, 500},
		{"day 55, 18 DNDR: works and judges under min_stake", 18 * dndr, day55, 500},
		{"after the welcome, without stake", 0, jcGenesis + 60*jcDay, 0},
	} {
		require.Equal(t, tc.held, f.keeper.JudgeHeldShareForTest(p, types.Miner{Stake: tc.stake}, 1000, tc.now), tc.name)
	}
	require.Equal(t, uint64(500), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: 15 * dndr}, 1000, day55), "its job pay is held on min_stake")
}

// (5b) The held seat pay: the source marks the seats of a welcomed judge as held, PayJudgeSeat pays half and
// queues half as held pay of the judge, and a cheating conviction takes that half to the treasury.
func TestJudgesWithoutStakeHeldSeatPayIsLostByAConviction(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	p.JudgePayMode = types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	// Day 55: the work asks 16.67 DNDR, so the judge at 10 DNDR judges alone, at its minimum (seatRoleMin).
	jcAt(f, 55)
	free, freeAddr := stakeMiner(t, f, 1, 0)
	staked, _ := stakeMiner(t, f, 60, 10*dndr)
	require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, free.MinerId, 2))
	require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, staked.MinerId, 3))
	seats, err := f.keeper.TakeJudgeSeats(f.ctx)
	require.NoError(t, err)
	require.Len(t, seats, 2)
	for _, s := range seats {
		switch s.MinerId {
		case free.MinerId:
			require.True(t, s.Held, "a judge the welcome covers is held")
			require.Equal(t, uint64(2), s.Shares)
		case staked.MinerId:
			require.False(t, s.Held, "a judge at its minimum is not")
		default:
			t.Fatalf("unknown seat %q", s.MinerId)
		}
	}

	const emission = "emission"
	f.bank.mod[emission] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(1000)))
	before := f.bank.balOf(freeAddr).AmountOf("udndr").Uint64()
	modBefore := moduleUdndr(f)
	require.NoError(t, f.keeper.PayJudgeSeat(f.ctx, emission, free.MinerId, freeAddr, 1000))
	require.Equal(t, before+500, f.bank.balOf(freeAddr).AmountOf("udndr").Uint64(), "half to the payee")
	require.Equal(t, modBefore+500, moduleUdndr(f), "half held in x/jobs")
	require.True(t, f.bank.mod[emission].IsZero(), "the whole amount left the emission module")
	held, es := hpQueue(t, f, free.MinerId)
	require.Equal(t, uint64(500), held)
	require.Len(t, es, 1)
	require.True(t, es[0].Held)

	m, err := f.keeper.Miner.Get(f.ctx, free.MinerId)
	require.NoError(t, err)
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &m, nil, p.SlashLeakBps))
	amt, _, n := hpForfeitEvent(f, free.MinerId)
	require.Equal(t, 1, n)
	require.Equal(t, "500", amt, "the held seat pay is lost to the treasury")
	require.Equal(t, 0, hpHeldCount(t, f, free.MinerId))

	// A judge no longer registered is paid in full.
	f.bank.mod[emission] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(1000)))
	ghost := sdk.AccAddress(make([]byte, 20))
	require.NoError(t, f.keeper.PayJudgeSeat(f.ctx, emission, "no-such-judge", ghost, 1000))
	require.Equal(t, uint64(1000), f.bank.balOf(ghost).AmountOf("udndr").Sub(richCoins().AmountOf("udndr")).Uint64())
}

// (5c) With open_phase.held_pay_bps at 0 no seat is held, during the welcome as after it: every seat then takes
// the trunk's path in x/emission, which x/emission/keeper/held_pay_parity_test.go::TestHeldPayParityWithTheTrunk
// checks to the udndr. The shares are the seat units, as on the trunk.
func TestJudgesWithoutStakeNoSeatIsHeldWithoutHeldPayBps(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	p.JudgePayMode = types.JudgePayMode_JUDGE_PAY_MODE_PRESENCE
	p.OpenPhase.HeldPayBps = 0
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	jcAt(f, 1)
	free, _ := stakeMiner(t, f, 1, 0)
	low, _ := stakeMiner(t, f, 60, 5*dndr)
	staked, _ := stakeMiner(t, f, 61, 10*dndr)
	units := map[string]uint64{free.MinerId: 2, low.MinerId: 1, staked.MinerId: 3}
	for _, day := range []int64{1, 45, 60} {
		jcAt(f, day)
		for id, n := range units {
			require.NoError(t, f.keeper.JudgeSeatUnits.Set(f.ctx, id, n))
		}
		seats, err := f.keeper.TakeJudgeSeats(f.ctx)
		require.NoError(t, err)
		require.Len(t, seats, 3, "day %d", day)
		for _, s := range seats {
			require.False(t, s.Held, "day %d: seat of %s held with held_pay_bps 0", day, s.MinerId)
			require.Equal(t, units[s.MinerId], s.Shares, "day %d", day)
		}
		require.Zero(t, f.keeper.JudgeHeldShareForTest(p, types.Miner{Stake: 0}, 1000, jcGenesis+day*jcDay))
	}
}

// (6) The required stake of each role along the ramp: 0 until day 30, at day 45 half of each minimum
// (10 DNDR for a miner, 5 for a judge), the minimum from day 60. CreateMiner asks the lower one.
func TestJudgesWithoutStakeRequiredStakeAtDay45(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	for _, tc := range []struct {
		day               int64
		miner, judge, reg uint64
	}{
		{1, 0, 0, 0},
		{30, 0, 0, 0},
		{45, 10 * dndr, 5 * dndr, 5 * dndr},
		{59, 19_333_333, 9_666_666, 9_666_666}, // 29 / 30 of each minimum, rounded down
		{60, 20 * dndr, 10 * dndr, 10 * dndr},
		{400, 20 * dndr, 10 * dndr, 10 * dndr},
	} {
		now := jcGenesis + tc.day*jcDay
		require.Equal(t, tc.miner, keeper.RequiredStakeForTest(p, now), "miner, day %d", tc.day)
		require.Equal(t, tc.judge, keeper.JudgeRequiredStakeForTest(p, now), "judge, day %d", tc.day)
		require.Equal(t, tc.reg, keeper.RegistrationStakeForTest(p, now), "registration, day %d", tc.day)
	}
	// 0 for the judge's minimum is min_stake: one minimum for both roles.
	p.Stake.JudgeMinStakeUdndr = 0
	keeper.RequireValidButForTheMode(t, p)
	require.Equal(t, 20*dndr, keeper.JudgeRequiredStakeForTest(p, jcGenesis+60*jcDay))
}

// (6b) The query gives the kit the same figures, at a given time or at the last block.
func TestJudgesWithoutStakeRequiredStakeQuery(t *testing.T) {
	f := initFixture(t)
	jcParams(t, f)
	jcAt(f, 45)
	q := keeper.NewQueryServerImpl(f.keeper)
	for role, want := range map[types.StakeRole][2]uint64{
		types.StakeRole_STAKE_ROLE_MINER: {10 * dndr, 20 * dndr},
		types.StakeRole_STAKE_ROLE_JUDGE: {5 * dndr, 10 * dndr},
		types.StakeRole_STAKE_ROLE_BOTH:  {10 * dndr, 20 * dndr},
	} {
		r, err := q.RequiredStake(f.ctx, &types.QueryRequiredStakeRequest{Role: role})
		require.NoError(t, err)
		require.Equal(t, want[0], r.RequiredStakeUdndr, role.String())
		require.Equal(t, want[1], r.RoleMinStakeUdndr, role.String())
		require.Equal(t, jcGenesis+45*jcDay, r.AtTime, "at_time 0 reads the last block")
		require.True(t, r.OpenPhaseActive)
	}
	r, err := q.RequiredStake(f.ctx, &types.QueryRequiredStakeRequest{Role: types.StakeRole_STAKE_ROLE_JUDGE, AtTime: jcGenesis + 60*jcDay})
	require.NoError(t, err)
	require.Equal(t, 10*dndr, r.RequiredStakeUdndr)
	require.False(t, r.OpenPhaseActive)
	_, err = q.RequiredStake(f.ctx, &types.QueryRequiredStakeRequest{})
	require.Error(t, err, "a role is required")
	_, err = q.RequiredStake(f.ctx, nil)
	require.Error(t, err)
}

// (7) After the welcome CreateMiner accepts a judge alone at 10 DNDR and refuses below; such an identity
// judges and is never drawn for work, which asks min_stake.
func TestJudgesWithoutStakeJudgeAloneAfterTheWelcome(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	jcAt(f, 60)
	srv := keeper.NewMsgServerImpl(f.keeper)
	_, err := lateMinerErr(t, f, srv, 1, 10*dndr-1)
	require.Error(t, err)
	id, err := lateMinerErr(t, f, srv, 40, 10*dndr)
	require.NoError(t, err)
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, 10*dndr, f.keeper.AppendJurorForTest(f.ctx, nil, id, m)[0].Stake, "it judges")

	// The work draw: three miners at min_stake and one at the judge's minimum, over twenty jobs.
	rp := keeper.RedundantTestParams()
	jcSchedule(&rp)
	rp.JudgePayMode = p.JudgePayMode
	keeper.RequireValidButForTheMode(t, rp)
	require.NoError(t, f.keeper.Params.Set(f.ctx, rp))
	var judgeOnly string
	for i, stake := range []uint64{20 * dndr, 20 * dndr, 20 * dndr, 10 * dndr} {
		mid := fmt.Sprintf("jw%d", i)
		op := ssAddr20(t, f, "jw-op-"+mid)
		require.NoError(t, gvSetMiner(f, f.ctx, mid, types.Miner{MinerId: mid, Creator: op, Operator: op, Stake: stake}))
		judgeOnly = mid
	}
	for j := 0; j < 20; j++ {
		jid := fmt.Sprintf("jwj%d", j)
		require.NoError(t, gvSetJob(f, f.ctx, jid, types.Job{JobId: jid, State: "open", Fee: 10000}))
		got, err := f.keeper.AssignedCommitteeOrderedForTest(f.ctx, jid, keeper.CommitteeSize)
		require.NoError(t, err)
		require.NotEmpty(t, got)
		require.NotContains(t, got, judgeOnly, "job %s: a stake below min_stake is never drawn for work", jid)
		require.NotContains(t, got, id)
	}
}

// (8) Registration is free of fees at the stake CreateMiner asks: at 0 DNDR with a fresh key during the
// welcome, at the judge's required stake on the ramp, and not below it.
func TestJudgesWithoutStakeFreeRegistrationAtTheRequiredStake(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	p.FreeMsgsPerMinerPerBlock, p.FreeMsgsPerBlock, p.FreeTxMaxGas = 4, 100, 1_000_000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	free := func(seed byte, stake uint64) bool {
		t.Helper()
		raw := make([]byte, 20)
		for i := range raw {
			raw[i] = seed + byte(i)
		}
		addr, err := f.addressCodec.BytesToString(raw)
		require.NoError(t, err)
		id, err := types.DeriveMinerID(raw)
		require.NoError(t, err)
		// The newcomer has nothing: 0 DNDR, no account funded by hand.
		f.bank.setBalance(sdk.AccAddress(raw), sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(stake))))
		ok, err := f.keeper.FreeWork(f.ctx, []sdk.Msg{&types.MsgCreateMiner{
			Creator: addr, MinerId: id, Stake: stake, EncPubkey: testEncPubkey,
		}}, [][]byte{raw}, true, 200_000)
		require.NoError(t, err)
		return ok
	}
	jcAt(f, 1)
	require.True(t, free(1, 0), "a newcomer at 0 DNDR registers without fees during the welcome")
	jcAt(f, 45)
	require.False(t, free(40, 5*dndr-1), "below the judge's required stake it pays")
	require.True(t, free(80, 5*dndr), "at the judge's required stake it is free")
	jcAt(f, 60)
	require.True(t, free(120, 10*dndr), "after the welcome, at the judge's minimum")
	require.False(t, free(160, 10*dndr-1))
}

// (8b) A registration at the stake of the welcome is free only when it cannot be a free failure: alone in its
// transaction, as the signer's first transaction, and with room in the registration window (adversarial
// review of 2026-11-26, abuse C1: eight copies in one transaction, or a registration past the cap, failed in
// the handler and consumed the block quota for nothing, at every block).
func TestJudgesWithoutStakeFreeRegistrationCannotFailForFree(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	p.FreeMsgsPerMinerPerBlock, p.FreeMsgsPerBlock, p.FreeTxMaxGas = 8, 100, 1_000_000
	p.RegistrationCap = &types.RegistrationCapParams{Enabled: true, WindowSeconds: 86400, CapPerWindow: 1}
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	jcAt(f, 1)
	reg := func(seed byte) (sdk.Msg, []byte) {
		raw := make([]byte, 20)
		for i := range raw {
			raw[i] = seed + byte(i)
		}
		addr, err := f.addressCodec.BytesToString(raw)
		require.NoError(t, err)
		id, err := types.DeriveMinerID(raw)
		require.NoError(t, err)
		return &types.MsgCreateMiner{Creator: addr, Operator: addr, MinerId: id, Stake: 0, EncPubkey: testEncPubkey}, raw
	}
	exempt := func(msgs []sdk.Msg, raw []byte, fresh bool) bool {
		t.Helper()
		ok, err := f.keeper.FreeWork(f.ctx, msgs, [][]byte{raw}, fresh, 200_000)
		require.NoError(t, err)
		return ok
	}
	m, raw := reg(1)
	require.False(t, exempt([]sdk.Msg{m, m}, raw, true), "two registrations in one transaction pay")
	require.False(t, exempt([]sdk.Msg{m}, raw, false), "a registration that is not the signer's first transaction pays")
	require.True(t, exempt([]sdk.Msg{m}, raw, true), "alone, first, with room: free")

	// The window takes one identity: once it is taken, the next registration pays until a new window.
	srv := keeper.NewMsgServerImpl(f.keeper)
	_, err := srv.CreateMiner(f.ctx, m.(*types.MsgCreateMiner))
	require.NoError(t, err)
	m2, raw2 := reg(60)
	require.False(t, exempt([]sdk.Msg{m2}, raw2, true), "the window is full: the registration pays")
	jcAt(f, 3)
	require.True(t, exempt([]sdk.Msg{m2}, raw2, true), "a new window has room")
}

// (9) The welcome withholds its privileges below the required stake of the moment: on the ramp a miner at 1
// DNDR, under the 10 DNDR of day 45, weighs its own stake instead of the entry weight, and still has half of
// its pay held.
func TestJudgesWithoutStakeWelcomeWithheldBelowTheRequiredStake(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	m, _ := stakeMiner(t, f, 1, 1*dndr)
	jcAt(f, 29)
	require.Equal(t, 5*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), "day 29: the entry weight")
	jcAt(f, 45)
	require.Equal(t, 1*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), "day 45: its own stake")
	require.Equal(t, uint64(500), f.keeper.HeldPayShareForTest(p, m, 1000, jcGenesis+45*jcDay), "the restriction stays")
	// A juror at 4 DNDR, under the judge's 5 DNDR of day 45, is no candidate.
	j, _ := stakeMiner(t, f, 60, 4*dndr)
	require.Empty(t, f.keeper.AppendJurorForTest(f.ctx, nil, j.MinerId, j))
}

// (10) The bounds of the judge's minimum.
func TestJudgesWithoutStakeJudgeMinStakeValidate(t *testing.T) {
	f := initFixture(t)
	p := jcParams(t, f)
	bad := func(mut func(*types.Params), why string) {
		t.Helper()
		q := p
		st := *p.Stake
		o := *p.OpenPhase
		q.Stake, q.OpenPhase = &st, &o
		mut(&q)
		err := keeper.OptimisticOverlay(q).Validate() // the fixture's redundant mode is refused before any stake rule
		require.Error(t, err, why)
		require.Contains(t, err.Error(), "judge_min_stake_udndr", why)
	}
	bad(func(q *types.Params) { q.Stake.JudgeMinStakeUdndr = q.MinStake + 1 }, "above min_stake")
	bad(func(q *types.Params) { q.Stake.JudgeMinStakeUdndr = 5*dndr - 1 }, "below the entry weight with the phase on")
	bad(func(q *types.Params) {
		q.OpenPhase.EntryStakeUdndr = 10*dndr + 1
		q.Stake.JudgeMinStakeUdndr = 10 * dndr
	}, "under the entry stake")
	ok := p
	st := *p.Stake
	st.JudgeMinStakeUdndr = 5*dndr - 1
	ok.Stake = &st
	o := *p.OpenPhase
	o.Enabled = false
	ok.OpenPhase = &o
	keeper.RequireValidButForTheMode(t, ok) // the entry weight binds only with the phase on
}
