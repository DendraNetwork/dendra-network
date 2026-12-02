package keeper_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G125 (R192, then R193 option A): a cheat by a miner the open phase welcomes without stake must not pay.
//
//   - The audit rate of a job is the larger of the ordinary rate and a high rate of its primary: a newcomer's
//     stake.newcomer_audit_bps, or 10000 for a welcomed miner while what a conviction would take from it is
//     below H* = ceil((10000 - a) x cap / a), a the ordinary rate of a job of the cap. The high rate applies only
//     when the job's frozen pool holds a full jury (audit_sampling.go::auditRate).
//   - A cheating conviction withdraws the welcome (stake.go::welcomeRevoked): no newcomer cap, no entry weight,
//     no held share, no presence floor. An upheld dispute gives it back; an exit does not.
//
// The values are the mainnet table's, through the r189 constants that
// stake_open_phase_welcome_table_test.go::TestWelcomeConstantsAreTheMainnetTable pins to it, so this bench runs
// without the table and runs on its values.

// g125Seed is the seed of every lottery of the bench.
const g125Seed = "g125-seed"

// g125MinerNet is the pay of a job of the cap to its miner, the fee net of fee_burn_bps, protocol_fee_bps and
// judge_share_bps (500 + 1500 + 800 bps on the table): what settleOptimistic holds for the miner at full hold.
const g125MinerNet uint64 = 720_000

// g125Params is r189Params with the audit and jury entries of the same table the rate and the jury read.
func g125Params(t *testing.T, f *fixture) types.Params {
	t.Helper()
	p := r189Params(t, f)
	p.AuditAdaptive = r189AuditAdaptive
	p.AuditProbationJobs = r189AuditProbationJobs
	p.AuditCommitteeDrawSize = r189AuditCommitteeDrawSize
	p.JudgeMissedDrawsMax = r189JudgeMissedDrawsMax
	p.AuditUnwindBlocks = r189AuditUnwindBlocks
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return p
}

// g125Ordinary is the ordinary rate of a job of this fee on the table, written by hand from
// audit_sampling.go::baseAuditBps: audit_sample_bps x (1 + fee / audit_adaptive), capped at 10000.
func g125Ordinary(fee uint64) uint64 {
	return min(r189AuditSampleBps+r189AuditSampleBps*fee/r189AuditAdaptive, 10000)
}

// g125HStar is H* = ceil((10000 - a) x cap / a), a the ordinary rate of a job of the cap, written by hand from
// audit_sampling.go::welcomeAuditThreshold.
func g125HStar() uint64 {
	a := g125Ordinary(r189NewcomerMaxFee)
	return ((10000-a)*r189NewcomerMaxFee + a - 1) / a
}

// g125Jurors registers n declared judges staked at stake.judge_min_stake_udndr (R273), before every job's pool
// froze, with seeds from seed0: each is an eligible juror of every job of the bench.
func g125Jurors(t *testing.T, f *fixture, seed0 byte, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		m, _ := stakeMiner(t, f, seed0+byte(i), r189JudgeMinStake)
		g125Declare(t, f, m.MinerId)
		ids = append(ids, m.MinerId)
	}
	return ids
}

// g125Declare writes what a judge declaration at height 1 leaves (adr059_judges_test.go::a59Declare).
func g125Declare(t *testing.T, f *fixture, id string) {
	t.Helper()
	require.NoError(t, f.keeper.MinerJudge.Set(f.ctx, id))
	require.NoError(t, f.keeper.MinerJudgeDeclaredHeight.Set(f.ctx, id, 1))
}

// g125Newcomer registers a miner at the current block time: a newcomer for stake.newcomer_seconds.
func g125Newcomer(t *testing.T, f *fixture, seed byte, stake uint64) types.Miner {
	t.Helper()
	m, _ := stakeMiner(t, f, seed, stake)
	require.NoError(t, f.keeper.MinerRegisteredTime.Set(f.ctx, m.MinerId, sdk.UnwrapSDKContext(f.ctx).BlockTime().Unix()))
	return m
}

// g125Client is the client of every job of the bench, an account with no coins.
func g125Client(t *testing.T, f *fixture) string {
	t.Helper()
	acc := sdk.AccAddress([]byte("client_g125_________"))
	s, err := f.addressCodec.BytesToString(acc)
	require.NoError(t, err)
	if _, ok := f.bank.bal[acc.String()]; !ok {
		f.bank.setBalance(acc, sdk.NewCoins())
	}
	return s
}

// g125Job stores an optimistic job of this fee served by minerID, as settleOptimistic leaves it at full hold:
// the miner's pay held (HeldFee, dated at welcomeHeight, funded in the module), its pool frozen at 40.
func g125Job(t *testing.T, f *fixture, id, minerID string, fee, held uint64) {
	t.Helper()
	require.NoError(t, f.keeper.Job.Set(f.ctx, id, types.Job{
		JobId: id, Fee: fee, MinerId: minerID, State: "open+paid+optimistic", Client: g125Client(t, f),
	}))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, id, 40))
	if held > 0 {
		require.NoError(t, f.keeper.HeldFee.Set(f.ctx, id, held))
		require.NoError(t, f.keeper.HeldSince.Set(f.ctx, id, uint64(welcomeHeight)))
		f.bank.mod[types.ModuleName] = f.bank.mod[types.ModuleName].Add(sdk.NewCoin("udndr", math.NewIntFromUint64(held)))
	}
}

// g125Rate is the audit rate of a stored job (audit_sampling.go::effectiveAuditBps).
func g125Rate(t *testing.T, f *fixture, p types.Params, id string) uint64 {
	t.Helper()
	job, err := f.keeper.Job.Get(f.ctx, id)
	require.NoError(t, err)
	return f.keeper.EffectiveAuditBpsForTest(f.ctx, p, job)
}

// g125Undrawn is the first id prefix-i the lottery on g125Seed leaves undrawn at the rate bps: only a higher
// rate selects it.
func g125Undrawn(prefix string, bps uint64) string {
	for i := 0; ; i++ {
		id := fmt.Sprintf("%s-%d", prefix, i)
		if keeper.AuditDrawForTest(g125Seed, id) >= bps {
			return id
		}
	}
}

// g125Lottery schedules the job's audit lottery at welcomeHeight and runs it on g125Seed, as the end blocker does.
func g125Lottery(t *testing.T, f *fixture, id string) {
	t.Helper()
	require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(welcomeHeight, id)))
	require.NoError(t, f.keeper.RunOptimisticAuditForTest(f.ctx, welcomeHeight, g125Seed))
}

// g125Conclude has every juror post v on the job's audit ("0" invalid, anything else valid), then runs the
// audit's deadline, which convicts or vindicates the primary.
func g125Conclude(t *testing.T, f *fixture, p types.Params, id string, jurors []string, v string) types.Job {
	t.Helper()
	for _, j := range jurors {
		aeVerdict(f, t, id, j, v)
	}
	require.NoError(t, f.keeper.ResolveDisputedAuditForTest(f.ctx, welcomeHeight+int64(r189AuditResolveTimeout), id, p))
	job, err := f.keeper.Job.Get(f.ctx, id)
	require.NoError(t, err)
	return job
}

// g125Balance is the udndr an account holds in the fixture's bank.
func g125Balance(f *fixture, addr string) uint64 {
	c, ok := f.bank.bal[addr]
	if !ok {
		return 0
	}
	return c.AmountOf("udndr").Uint64()
}

// g125Held is the miner's held pay, the sum of its held queue entries.
func g125Held(t *testing.T, f *fixture, minerID string) uint64 {
	t.Helper()
	es, err := f.keeper.MinerUnbondingForTest(f.ctx, minerID)
	require.NoError(t, err)
	var sum uint64
	for _, e := range es {
		if e.Held {
			sum += e.Amount
		}
	}
	return sum
}

// g125Hold queues amt of held pay for the miner, as a pay does (held_pay.go::queueHeldPay).
func g125Hold(t *testing.T, f *fixture, p types.Params, m types.Miner, amt uint64) {
	t.Helper()
	require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, m.MinerId, m.Operator, amt, *p.OpenPhase, "held"))
}

// g125Welcome reads the welcome of a stored miner: its draw weight, whether it covers a job of the cap, and
// whether it is drawn under the newcomer rules.
func g125Welcome(t *testing.T, f *fixture, p types.Params, id string) (weight uint64, covers, restricted bool) {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	return f.keeper.DrawWeightForTest(f.ctx, id, m, p), f.keeper.CoversJobForTest(f.ctx, id, m, p, r189NewcomerMaxFee),
		f.keeper.RestrictedMinerForTest(f.ctx, id, m, p)
}

// g125RequireWelcomed and g125RequireWithdrawn read the welcome of a miner without stake, on and off.
func g125RequireWelcomed(t *testing.T, f *fixture, p types.Params, id, msg string) {
	t.Helper()
	w, c, r := g125Welcome(t, f, p, id)
	require.Equal(t, r189ZeroStakeDrawWeight, w, msg+": the entry weight")
	require.True(t, c, msg+": a job of the cap")
	require.True(t, r, msg+": drawn under the newcomer rules")
}

// A withdrawal leaves the rules a miner is drawn under (restrictedMiner) and takes what they grant beyond its own
// stake (stake.go::welcomeOf): without stake, no weight and no job.
func g125RequireWithdrawn(t *testing.T, f *fixture, p types.Params, id, msg string) {
	t.Helper()
	w, c, _ := g125Welcome(t, f, p, id)
	require.Equal(t, uint64(0), w, msg+": no weight without stake")
	require.False(t, c, msg+": no job of the cap")
}

// g125Revocations reads the convictions a genesis carries. The field is read by reflection so that this file
// builds on the tree before G125, where the case is then red by assertion.
func g125Revocations(t *testing.T, gs *types.GenesisState) [][2]string {
	t.Helper()
	v := reflect.ValueOf(gs).Elem().FieldByName("WelcomeRevoked")
	require.True(t, v.IsValid(), "the genesis has no WelcomeRevoked field: a withdrawn welcome does not travel")
	out := make([][2]string, 0, v.Len())
	for i := 0; i < v.Len(); i++ {
		e := v.Index(i)
		out = append(out, [2]string{e.FieldByName("MinerId").String(), e.FieldByName("JobId").String()})
	}
	return out
}

// g125SetRevocations writes the convictions a genesis carries, by reflection for the same reason.
func g125SetRevocations(t *testing.T, gs *types.GenesisState, revs [][2]string) {
	t.Helper()
	v := reflect.ValueOf(gs).Elem().FieldByName("WelcomeRevoked")
	require.True(t, v.IsValid(), "the genesis has no WelcomeRevoked field")
	s := reflect.MakeSlice(v.Type(), 0, len(revs))
	for _, r := range revs {
		e := reflect.New(v.Type().Elem()).Elem()
		e.FieldByName("MinerId").SetString(r[0])
		e.FieldByName("JobId").SetString(r[1])
		s = reflect.Append(s, e)
	}
	v.Set(s)
}

// The table's figures, by hand: a job of the cap is audited at 2333 bps, and H* is 3 286 327 udndr, the
// 3.29 DNDR the economy review of the welcome found.
func TestG125TheTableGivesTheReviewFigures(t *testing.T) {
	require.Equal(t, uint64(2333), g125Ordinary(r189NewcomerMaxFee))
	require.Equal(t, uint64(3_286_327), g125HStar())
}

// Below a full jury (pool < size) a welcomed miner without stake and a newcomer are audited at the ordinary
// rate, and an honest job the lottery leaves undrawn is paid: the welcomed one half now and half held, the
// newcomer (staked at min_stake, not welcomed) in full.
func TestG125BelowAFullJuryTheRateIsOrdinaryAndTheHonestJobIsPaid(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay) // day 10
	w := welcomeMiner(t, f, 1, 0)
	n := g125Newcomer(t, f, 2, r189MinStake)
	g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize)-1)
	require.True(t, f.keeper.RestrictedMinerForTest(f.ctx, w.MinerId, w, p), "premise: welcomed")
	require.Equal(t, r189NewcomerAuditBps, f.keeper.NewcomerAuditBpsForTest(f.ctx, n.MinerId), "premise: a newcomer")

	ordinary := g125Ordinary(r189NewcomerMaxFee)
	wJob, nJob := g125Undrawn("w", ordinary), g125Undrawn("n", ordinary)
	g125Job(t, f, wJob, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	g125Job(t, f, nJob, n.MinerId, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, ordinary, g125Rate(t, f, p, wJob), "welcomed, %d jurors for %d seats", r189AuditCommitteeDrawSize-1, r189AuditCommitteeDrawSize)
	require.Equal(t, ordinary, g125Rate(t, f, p, nJob), "newcomer, %d jurors for %d seats", r189AuditCommitteeDrawSize-1, r189AuditCommitteeDrawSize)

	wBefore, nBefore := g125Balance(f, w.Operator), g125Balance(f, n.Operator)
	g125Lottery(t, f, wJob)
	g125Lottery(t, f, nJob)
	for _, id := range []string{wJob, nJob} {
		job, err := f.keeper.Job.Get(f.ctx, id)
		require.NoError(t, err)
		require.NotContains(t, job.State, "disputed", "%s: undrawn", id)
		has, err := f.keeper.HeldFee.Has(f.ctx, id)
		require.NoError(t, err)
		require.False(t, has, "%s: released", id)
	}
	require.Equal(t, g125MinerNet/2, g125Balance(f, w.Operator)-wBefore, "welcomed: half paid now")
	require.Equal(t, g125MinerNet/2, g125Held(t, f, w.MinerId), "welcomed: half held")
	require.Equal(t, g125MinerNet, g125Balance(f, n.Operator)-nBefore, "staked newcomer: paid in full")
}

// The high rate arms at the seat count exactly: size - 1 eligible jurors besides the primary give the ordinary
// rate, size and more give 10000. The count leaves out the primary's own id and nothing else: a miner of the
// primary's operator counts, though it never sits on the primary's jury (audit_sampling.go::auditRate).
func TestG125AFullJuryArmsTheHighRateAtTheSeatCount(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	size := int(r189AuditCommitteeDrawSize)
	ordinary := g125Ordinary(r189NewcomerMaxFee)
	// w, welcomed without stake; n, a newcomer staked at min_stake and declared a judge, so eligible on
	// w's jury; s, a miner of w's operator staked and declared, eligible on n's jury and counted for w's, from
	// which the draw excludes it. The primary alone is never counted for its own jury.
	w := welcomeMiner(t, f, 1, 0)
	n := g125Newcomer(t, f, 2, r189MinStake)
	g125Declare(t, f, n.MinerId)
	sibling := types.Miner{MinerId: "g125-sibling", Creator: ssAddr20(t, f, "g125-sibling"), Operator: w.Operator, Stake: r189JudgeMinStake}
	require.NoError(t, f.keeper.Miner.Set(f.ctx, sibling.MinerId, sibling))
	require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, sibling.MinerId, 0))
	g125Declare(t, f, sibling.MinerId)
	g125Job(t, f, "w", w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	g125Job(t, f, "n", n.MinerId, r189NewcomerMaxFee, g125MinerNet)

	g125Jurors(t, f, 100, size-3)
	require.Equal(t, ordinary, g125Rate(t, f, p, "w"), "size - 1 besides w: the jurors, n and s")
	require.Equal(t, ordinary, g125Rate(t, f, p, "n"), "size - 2 besides n: the jurors and s")
	g125Jurors(t, f, 130, 1)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "w"), "size besides w exactly, s counted")
	require.Equal(t, ordinary, g125Rate(t, f, p, "n"), "size - 1 besides n: n itself, an eligible juror, is not counted")
	g125Jurors(t, f, 140, 1)
	require.Equal(t, r189NewcomerAuditBps, g125Rate(t, f, p, "n"), "size besides n exactly: the newcomer's rate")
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "w"), "size + 1 besides w")
	g125Jurors(t, f, 150, 2)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "w"), "size + 3 besides w")
	require.Equal(t, r189NewcomerAuditBps, g125Rate(t, f, p, "n"), "size + 2 besides n")

	// The lottery draws a selected job as drawAuditCommittee draws it, with the governance account as the
	// disputer of record: s, counted at the gate, is not on w's jury.
	id := g125Undrawn("draw", ordinary)
	g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	gov, err := f.addressCodec.BytesToString(f.keeper.GetAuthority())
	require.NoError(t, err)
	want, err := f.keeper.DrawAuditCommitteeForTest(f.ctx, g125Seed, id, w.MinerId, gov)
	require.NoError(t, err)
	require.Len(t, want, size)
	require.NotContains(t, want, sibling.MinerId)
	g125Lottery(t, f, id)
	got, err := f.keeper.AuditCommittee.Get(f.ctx, id)
	require.NoError(t, err, "selected at 10000 though undrawn at the ordinary rate")
	require.Equal(t, strings.Join(want, ","), got)
}

// The take switches the rate at H*: at H* - 1 the job is audited at 10000, at H* at the ordinary rate. The
// stake counts by slash_leak_bps, rounded down as slashMiner rounds it. Then the two ends of the formula: no
// cap gives a threshold of 0, no ordinary audit an infinite one.
func TestG125TheHeldThresholdIsHStar(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize))
	hStar := g125HStar()
	ordinary := g125Ordinary(r189NewcomerMaxFee)

	bare := welcomeMiner(t, f, 1, 0)
	g125Job(t, f, "bare", bare.MinerId, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "bare"), "take 0")
	g125Hold(t, f, p, bare, hStar-1)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "bare"), "take H* - 1")
	g125Hold(t, f, p, bare, 1)
	require.Equal(t, hStar, g125Held(t, f, bare.MinerId))
	require.Equal(t, ordinary, g125Rate(t, f, p, "bare"), "take H*")

	// 1 000 001 staked: slash_leak_bps takes 800 000.8, rounded down to 800 000.
	const stake = 1_000_001
	staked := welcomeMiner(t, f, 2, stake)
	fromStake := stake * r189SlashLeakBps / 10000
	require.Equal(t, uint64(800_000), fromStake)
	g125Job(t, f, "staked", staked.MinerId, r189NewcomerMaxFee, g125MinerNet)
	g125Hold(t, f, p, staked, hStar-fromStake-1)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "staked"), "take H* - 1, the stake counted")
	g125Hold(t, f, p, staked, 1)
	require.Equal(t, ordinary, g125Rate(t, f, p, "staked"), "take H*, the stake counted")

	// No cap: H* is 0, so the welcome never arms the high rate.
	noCap := p
	sp := *p.Stake
	sp.NewcomerMaxFeeUdndr = 0
	noCap.Stake = &sp
	fresh := welcomeMiner(t, f, 3, 0)
	g125Job(t, f, "fresh", fresh.MinerId, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "fresh"), "premise: armed with the cap")
	require.Equal(t, ordinary, g125Rate(t, f, noCap, "fresh"), "cap 0")
	// No ordinary audit: H* is infinite, so a take past the old H* is still audited at 10000.
	noAudit := p
	noAudit.AuditSampleBps = 0
	require.Equal(t, uint64(10000), g125Rate(t, f, noAudit, "bare"), "audit_sample_bps 0")
}

// The lock of step 0 is gone. Without a full jury a welcomed miner without stake is never held at 100 %: it is
// drawn at the ordinary rate, paid, and its held pay grows; once its take reaches H* it stays at the ordinary
// rate when the jury fills, while a fresh one is armed. Then a full jury that never answers: each unanswered
// seat is billed once per unwound audit (judge.go::billUnansweredSeat), after judge_missed_draws_max the jurors
// leave the pool, and the rate falls back to the ordinary one.
func TestG125TheStep0LockIsGone(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	hStar := g125HStar()
	ordinary := g125Ordinary(r189NewcomerMaxFee)
	w := welcomeMiner(t, f, 1, 0)

	jobs := 0
	for g125Held(t, f, w.MinerId) < hStar {
		id := g125Undrawn(fmt.Sprintf("lock%d", jobs), ordinary)
		g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
		require.Equal(t, ordinary, g125Rate(t, f, p, id), "job %d without a jury", jobs)
		before, held := g125Balance(f, w.Operator), g125Held(t, f, w.MinerId)
		g125Lottery(t, f, id)
		require.Equal(t, g125MinerNet/2, g125Balance(f, w.Operator)-before, "job %d paid", jobs)
		require.Equal(t, held+g125MinerNet/2, g125Held(t, f, w.MinerId), "job %d: the held pay grows", jobs)
		jobs++
	}
	require.Equal(t, int((hStar+g125MinerNet/2-1)/(g125MinerNet/2)), jobs, "ceil(H* / half the pay) jobs")

	jurors := g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize))
	g125Job(t, f, "after", w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, ordinary, g125Rate(t, f, p, "after"), "take >= H*: ordinary with a full jury")
	fresh := welcomeMiner(t, f, 2, 0)
	g125Job(t, f, "fresh", fresh.MinerId, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "fresh"), "twin: take 0, full jury")

	// The jury goes mute: every audit of the fresh miner opens, nobody answers, and it is unwound.
	before := g125Balance(f, fresh.Operator)
	for i := uint64(0); i < r189JudgeMissedDrawsMax; i++ {
		id := fmt.Sprintf("mute%d", i)
		g125Job(t, f, id, fresh.MinerId, r189NewcomerMaxFee, g125MinerNet)
		require.Equal(t, uint64(10000), g125Rate(t, f, p, id), "mute audit %d: the jurors are still in the pool", i)
		g125Lottery(t, f, id)
		seats, err := f.keeper.AuditCommittee.Get(f.ctx, id)
		require.NoError(t, err, "mute audit %d opens", i)
		require.Len(t, strings.Split(seats, ","), len(jurors))
		require.True(t, f.keeper.UnwindStrandedRetentionForTest(f.ctx, welcomeHeight+int64(r189AuditUnwindBlocks), id, p), "mute audit %d unwound", i)
		for _, j := range jurors {
			n, err := f.keeper.MinerMissedDraws.Get(f.ctx, j)
			require.NoError(t, err)
			require.Equal(t, i+1, n, "juror %s billed once per unwound audit", j)
		}
	}
	require.Equal(t, before, g125Balance(f, fresh.Operator), "unwound: the miner is paid nothing")
	g125Job(t, f, "afterMute", fresh.MinerId, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, ordinary, g125Rate(t, f, p, "afterMute"), "the mute jurors left the pool: ordinary again")
}

// A cheating conviction withdraws the welcome, of a welcomed miner and of a newcomer alike: no weight without
// stake, no job of the cap, no presence floor beyond its stake. The restrictions stay: the newcomer's audit
// rate, and the held share of the pay of a miner still below min_stake.
func TestG125AConvictionWithdrawsTheWelcome(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	at(f, 1, welcomeGenesis+9*welcomeDay)
	w := welcomeMiner(t, f, 1, 0)
	n := g125Newcomer(t, f, 2, 0)
	small := welcomeMiner(t, f, 3, 3*dndr)
	for _, m := range []types.Miner{w, n, small} {
		require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: 1, Low: m.Stake}))
		require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 50))
	}
	g125RequireWelcomed(t, f, p, w.MinerId, "welcomed before")
	g125RequireWelcomed(t, f, p, n.MinerId, "newcomer before")
	at(f, 100, welcomeGenesis+9*welcomeDay)
	got := presenceOf(t, f, 1, 100)
	for _, m := range []types.Miner{w, n, small} {
		require.Equal(t, r189PresenceFloor, got[m.Creator], "%s: the presence floor before", m.MinerId)
	}

	for _, m := range []types.Miner{w, n, small} {
		require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &m, nil, r189SlashLeakBps))
	}
	g125RequireWithdrawn(t, f, p, w.MinerId, "welcomed after")
	g125RequireWithdrawn(t, f, p, n.MinerId, "newcomer after")
	require.Equal(t, r189NewcomerAuditBps, f.keeper.NewcomerAuditBpsForTest(f.ctx, n.MinerId), "the newcomer's audit stays")
	stored, err := f.keeper.Miner.Get(f.ctx, small.MinerId)
	require.NoError(t, err)
	require.Equal(t, 3*dndr-3*dndr*r189SlashLeakBps/10000, stored.Stake, "premise: 80 % slashed")
	require.Equal(t, stored.Stake, f.keeper.DrawWeightForTest(f.ctx, small.MinerId, stored, p), "its own stake, not the entry weight")

	// The held share stays: a pay released now is still half held. It is a restriction, not a privilege
	// (stake.go::heldPayShare): the miner has no more stake for a slash to take than before its conviction, and
	// its next conviction forfeits what is held. Paying it in full was a reward for being convicted.
	g125Job(t, f, "pay", w.MinerId, r189NewcomerMaxFee, g125MinerNet)
	job, err := f.keeper.Job.Get(f.ctx, "pay")
	require.NoError(t, err)
	before := g125Balance(f, w.Operator)
	f.keeper.ReleaseHeldForTest(f.ctx, &job)
	require.Equal(t, g125MinerNet/2, g125Balance(f, w.Operator)-before, "half paid")
	require.Equal(t, g125MinerNet/2, g125Held(t, f, w.MinerId), "half held")

	// No presence floor: without stake nothing, with a stake its own stake.
	for _, m := range []types.Miner{w, n, small} {
		require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 150))
	}
	at(f, 200, welcomeGenesis+9*welcomeDay)
	got = presenceOf(t, f, 100, 200)
	require.NotContains(t, got, w.Creator, "welcomed without stake: no presence")
	require.NotContains(t, got, n.Creator, "newcomer without stake: no presence")
	require.Equal(t, stored.Stake, got[small.Creator], "its own stake, not the floor")
}

// An upheld dispute of the conviction gives the welcome back, a miner with no stake and no held pay included (its
// restitution is 0). Another conviction of the same miner keeps it withdrawn. The restitution path is ResolveDispute:
// the re-adjudication that vindicated a redundant committee's conviction compared embeddings, retired since G154,
// and AdjudicateDispute refuses such a job (g154_sealed_embedding_test.go::TestG154OpenRedoJuryVotesByItsVerdicts).
func TestG125AnUpheldDisputeGivesTheWelcomeBack(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	gov, err := f.addressCodec.BytesToString(f.keeper.GetAuthority())
	require.NoError(t, err)
	disputer := ssAddr20(t, f, "g125-disputer")
	twice := welcomeMiner(t, f, 1, 0)
	once := welcomeMiner(t, f, 2, 0)

	convict := func(m types.Miner, id string, disputed bool) {
		state := "settled"
		if disputed {
			state = "settled+disputed"
		}
		job := types.Job{JobId: id, Fee: r189NewcomerMaxFee, State: state, Disputer: disputer, Client: g125Client(t, f)}
		require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, id, 40))
		require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &m, &job, r189SlashLeakBps))
		require.Len(t, job.SlashRecords, 1, "premise: the conviction is recorded on its job")
		require.NoError(t, f.keeper.Job.Set(f.ctx, id, job))
	}
	convict(twice, "c-a", true)
	convict(twice, "c-b", false)
	convict(once, "c-c", true)
	g125RequireWithdrawn(t, f, p, twice.MinerId, "convicted twice")
	g125RequireWithdrawn(t, f, p, once.MinerId, "convicted once")

	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: gov, JobId: "c-a", Upheld: true})
	require.NoError(t, err)
	g125RequireWithdrawn(t, f, p, twice.MinerId, "one of two convictions overturned")
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: gov, JobId: "c-c", Upheld: true})
	require.NoError(t, err)
	g125RequireWelcomed(t, f, p, once.MinerId, "its one conviction overturned")
}

// Leaving and registering the same id again does not bring the welcome back, whether the miner left after its
// conviction or before it.
func TestG125ExitAndReturnDoNotBringTheWelcomeBack(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	srv := keeper.NewMsgServerImpl(f.keeper)
	id, err := lateMinerErr(t, f, srv, 7, 0)
	require.NoError(t, err)
	g125RequireWelcomed(t, f, p, id, "registered")
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &m, nil, r189SlashLeakBps))
	g125RequireWithdrawn(t, f, p, id, "convicted")

	_, err = srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: m.Creator, MinerId: id})
	require.NoError(t, err)
	again, err := lateMinerErr(t, f, srv, 7, 0)
	require.NoError(t, err)
	require.Equal(t, id, again, "premise: the same id")
	require.Equal(t, r189NewcomerAuditBps, f.keeper.NewcomerAuditBpsForTest(f.ctx, id), "premise: a newcomer again")
	g125RequireWithdrawn(t, f, p, id, "registered again")

	// A primary whose record is gone when its audit convicts it (antievasion.go::slashCheatedPrimary, the
	// branch of a vanished primary) loses its welcome all the same.
	jurors := g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize))
	gone, err := lateMinerErr(t, f, srv, 9, 0)
	require.NoError(t, err)
	g125Job(t, f, "gone", gone, r189NewcomerMaxFee, g125MinerNet)
	require.Equal(t, uint64(10000), g125Rate(t, f, p, "gone"))
	g125Lottery(t, f, "gone")
	require.NoError(t, f.keeper.Miner.Remove(f.ctx, gone))
	job := g125Conclude(t, f, p, "gone", jurors, "0")
	require.Contains(t, job.State, "+resolved+clawed+quorum")
	back, err := lateMinerErr(t, f, srv, 9, 0)
	require.NoError(t, err)
	require.Equal(t, gone, back, "premise: the same id")
	g125RequireWithdrawn(t, f, p, gone, "convicted after its record went, registered again")
}

// The convictions travel through a genesis, for a registered miner and with no job alike, and a genesis that
// repeats one or names no miner is refused.
func TestG125RevocationsTravelThroughAGenesis(t *testing.T) {
	f := initFixture(t)
	p := g125Params(t, f)
	welcomeAt(f, 9*welcomeDay)
	w := welcomeMiner(t, f, 1, 0)
	n := welcomeMiner(t, f, 2, 0)
	job := types.Job{JobId: "gj", Fee: r189NewcomerMaxFee, State: "settled", Client: g125Client(t, f)}
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "gj", 40))
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &w, &job, r189SlashLeakBps))
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &n, nil, r189SlashLeakBps))
	// A second conviction of the same miner on another job is its own entry, not a duplicate.
	job2 := types.Job{JobId: "gj2", Fee: r189NewcomerMaxFee, State: "settled", Client: g125Client(t, f)}
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "gj2", 40))
	require.NoError(t, f.keeper.CheatConvictForTest(f.ctx, &w, &job2, r189SlashLeakBps))

	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs, "two convictions of one miner on two jobs are valid")
	revs := g125Revocations(t, gs)
	require.ElementsMatch(t, [][2]string{{w.MinerId, "gj"}, {w.MinerId, "gj2"}, {n.MinerId, ""}}, revs)

	g := initFixture(t)
	welcomeAt(g, 9*welcomeDay)
	require.NoError(t, g.keeper.InitGenesis(g.ctx, *gs))
	g125RequireWithdrawn(t, g, p, w.MinerId, "imported, convicted on a job")
	g125RequireWithdrawn(t, g, p, n.MinerId, "imported, convicted without a job")
	again, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	require.ElementsMatch(t, revs, g125Revocations(t, again))

	dup := *gs
	g125SetRevocations(t, &dup, append(append([][2]string{}, revs...), revs[0]))
	require.ErrorContains(t, keeper.ValidateButForTheMode(dup), "welcome_revoked: duplicated")
	noMiner := *gs
	g125SetRevocations(t, &noMiner, [][2]string{{"", "gj"}})
	require.ErrorContains(t, keeper.ValidateButForTheMode(noMiner), "welcome_revoked: an entry without a miner")
}

// The economy of the phase on the mainnet table, with a full jury.
func TestG125TheEconomyOfTheWelcome(t *testing.T) {
	setup := func(t *testing.T) (*fixture, types.Params, []string) {
		f := initFixture(t)
		p := g125Params(t, f)
		welcomeAt(f, 9*welcomeDay)
		return f, p, g125Jurors(t, f, 100, int(r189AuditCommitteeDrawSize))
	}
	hStar := g125HStar()

	// A miner without stake that cheats on every job keeps nothing: each job is drawn at 10000 and convicted,
	// the conviction withdraws the welcome, and a job it was drawn for before the conviction is still audited
	// at 10000 (audit_sampling.go::welcomeAuditArmed).
	t.Run("zero stake cheating on every job", func(t *testing.T) {
		f, p, jurors := setup(t)
		w := welcomeMiner(t, f, 1, 0)
		g125Job(t, f, "c1", w.MinerId, r189NewcomerMaxFee/2, g125MinerNet/2)
		g125Job(t, f, "c2", w.MinerId, r189NewcomerMaxFee/2, g125MinerNet/2)
		client := g125Client(t, f)
		before, clientBefore := g125Balance(f, w.Operator), g125Balance(f, client)
		for _, id := range []string{"c1", "c2"} {
			require.Equal(t, uint64(10000), g125Rate(t, f, p, id), id)
			g125Lottery(t, f, id)
			job := g125Conclude(t, f, p, id, jurors, "0")
			require.Contains(t, job.State, "+resolved+clawed+quorum", "%s convicted", id)
			g125RequireWithdrawn(t, f, p, w.MinerId, id)
		}
		require.Equal(t, before, g125Balance(f, w.Operator), "nothing paid")
		require.Equal(t, uint64(0), g125Held(t, f, w.MinerId), "nothing held")
		require.Equal(t, g125MinerNet, g125Balance(f, client)-clientBefore, "the client gets the held pay back")
	})

	// A one-off cheat of a miner whose take is H* loses in expectation at every fee from 1 udndr to the cap:
	// (10000 - a) x fee <= a x H*, a the rate the chain draws the job at, the gain being at most the fee. At
	// H* - 1 the job is drawn at 10000 and the cheat loses its take outright.
	t.Run("a one-off cheat at H*", func(t *testing.T) {
		f, p, _ := setup(t)
		atH := welcomeMiner(t, f, 1, 0)
		belowH := welcomeMiner(t, f, 2, 0)
		g125Hold(t, f, p, atH, hStar)
		g125Hold(t, f, p, belowH, hStar-1)
		g125Job(t, f, "at", atH.MinerId, r189NewcomerMaxFee, g125MinerNet)
		g125Job(t, f, "below", belowH.MinerId, r189NewcomerMaxFee, g125MinerNet)
		jobAt, err := f.keeper.Job.Get(f.ctx, "at")
		require.NoError(t, err)
		jobBelow, err := f.keeper.Job.Get(f.ctx, "below")
		require.NoError(t, err)
		fees := 0
		for fee := uint64(1); ; fee += 997 {
			fee = min(fee, r189NewcomerMaxFee)
			jobAt.Fee, jobBelow.Fee = fee, fee
			a := f.keeper.EffectiveAuditBpsForTest(f.ctx, p, jobAt)
			require.Equal(t, g125Ordinary(fee), a, "fee %d at H*", fee)
			require.LessOrEqual(t, (10000-a)*fee, a*hStar, "fee %d: EV > 0 at H*", fee)
			require.Equal(t, uint64(10000), f.keeper.EffectiveAuditBpsForTest(f.ctx, p, jobBelow), "fee %d at H* - 1", fee)
			fees++
			if fee == r189NewcomerMaxFee {
				break
			}
		}
		require.Greater(t, fees, 1000)
	})

	// Several identities: each new one is audited at 10000 while its take is below H*, and loses its welcome
	// at its first conviction; the others keep theirs.
	t.Run("several identities", func(t *testing.T) {
		f, p, jurors := setup(t)
		ids := []types.Miner{welcomeMiner(t, f, 1, 0), welcomeMiner(t, f, 2, 0), welcomeMiner(t, f, 3, 0)}
		for i, m := range ids {
			id := fmt.Sprintf("i%d", i)
			g125Job(t, f, id, m.MinerId, r189NewcomerMaxFee, g125MinerNet)
			require.Equal(t, uint64(10000), g125Rate(t, f, p, id), "identity %d", i)
		}
		g125Lottery(t, f, "i0")
		g125Conclude(t, f, p, "i0", jurors, "0")
		g125RequireWithdrawn(t, f, p, ids[0].MinerId, "the convicted identity")
		for i, m := range ids[1:] {
			g125RequireWelcomed(t, f, p, m.MinerId, fmt.Sprintf("identity %d", i+1))
			require.Equal(t, uint64(10000), g125Rate(t, f, p, fmt.Sprintf("i%d", i+1)), "identity %d", i+1)
		}
		late := g125Newcomer(t, f, 4, 0)
		g125Job(t, f, "i3", late.MinerId, r189NewcomerMaxFee, g125MinerNet)
		require.Equal(t, uint64(10000), g125Rate(t, f, p, "i3"), "a new identity")
	})

	// The honest miner: audited at 10000, paid at each job its jury concludes, nothing retained beyond the
	// held half (open_phase.held_pay_bps 5000), and its welcome intact.
	t.Run("the honest miner", func(t *testing.T) {
		f, p, jurors := setup(t)
		w := welcomeMiner(t, f, 1, 0)
		before := g125Balance(f, w.Operator)
		for i := 0; i < 3; i++ {
			id := fmt.Sprintf("h%d", i)
			g125Job(t, f, id, w.MinerId, r189NewcomerMaxFee, g125MinerNet)
			require.Equal(t, uint64(10000), g125Rate(t, f, p, id), id)
			g125Lottery(t, f, id)
			job := g125Conclude(t, f, p, id, jurors, "valid")
			require.Contains(t, job.State, "+resolved+vindicated+quorum", id)
			paid := uint64(i+1) * g125MinerNet / 2
			require.Equal(t, paid, g125Balance(f, w.Operator)-before, "%s: half paid", id)
			require.Equal(t, paid, g125Held(t, f, w.MinerId), "%s: half held, no more", id)
		}
		g125RequireWelcomed(t, f, p, w.MinerId, "honest")
	})
}
