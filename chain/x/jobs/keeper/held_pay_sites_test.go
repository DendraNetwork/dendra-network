package keeper_test

import (
	"sort"
	"strings"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Benches of the held pay of the open phase (G120): every job payment to a miner goes through
// keeper/held_pay.go::payMinerShare, which pays a miner below min_stake half its pay during the phase and
// queues the other half for its payee as a held entry of the unbonding queue (stake_queue.go). One case per
// payment site here; maturity in held_pay_maturity_test.go, sanctions in held_pay_sanction_test.go.
//
// Every case runs on the launch schedule the owner fixed (R189): 30 days without stake (entry_stake_udndr 0,
// ramp_start_time = ramp_end_time = end_time = genesis + 30 days, min_stake 30 DNDR), held_pay_bps 5000,
// held_pay_seconds 1 209 600, held_pay_to_stake true. What a case checks is read from the bank, the queue and
// the pools, never from the function under test.

const (
	hpGenesis = int64(1_700_000_000)
	hpDay     = int64(24 * 3600)
	hpHold    = int64(1_209_600)
	hpBps     = uint64(5000)
	hpHeight  = int64(10)
)

// hpLaunch moves the fixture to the first day after genesis, at height hpHeight, and arms the open phase
// as R189 fixed it.
func hpLaunch(t *testing.T, f *fixture) types.Params {
	t.Helper()
	at(f, hpHeight, hpGenesis+hpDay)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.MinStake = 30 * dndr
	end := hpGenesis + 30*hpDay
	p.OpenPhase = &types.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0, RampStartTime: end, RampEndTime: end, EndTime: end,
		HeldPayBps: hpBps, HeldPaySeconds: uint64(hpHold), HeldPayToStake: true}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return p
}

// hpSet changes the stored params.
func hpSet(t *testing.T, f *fixture, mut func(*types.Params)) types.Params {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	mut(&p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return p
}

func hpCoins(amt uint64) sdk.Coins {
	return sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(amt)))
}

// hpFund adds coins to the module, as an escrow or a bond leaves them there.
func hpFund(f *fixture, amt uint64) {
	if amt > 0 {
		f.bank.mod[types.ModuleName] = f.bank.mod[types.ModuleName].Add(hpCoins(amt)...)
	}
}

// hpZero makes an account start at zero: the mock bank reads an account it has never seen as rich.
func hpZero(t *testing.T, f *fixture, addr string) {
	t.Helper()
	bz, err := f.addressCodec.StringToBytes(addr)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(bz), sdk.NewCoins())
}

// hpMiner registers a miner with its bond in the module, its creator and its operator (its payee) at zero.
// It returns the payee.
func hpMiner(t *testing.T, f *fixture, id string, stake uint64) string {
	t.Helper()
	op, cr := ssAddr20(t, f, "hp-op-"+id), ssAddr20(t, f, "hp-cr-"+id)
	require.NoError(t, gvSetMiner(f, f.ctx, id, types.Miner{MinerId: id, Creator: cr, Operator: op, Stake: stake}))
	hpZero(t, f, op)
	hpZero(t, f, cr)
	hpFund(f, stake)
	return op
}

// hpJob opens a job of this fee on a work committee anchored in the order of its ids, with each member's
// commit, the escrow in the module and the client at zero. It returns the client. Each commit is primary and
// carries an answer hash (F15) and, as its result_commit, the embedding hash of the answer text it is given
// (G154, fixtureResultFor: equal texts, equal hashes), as CreateCommit and the genesis both require, so the
// exports the held-pay benches validate are states the chain could hold.
func hpJob(t *testing.T, f *fixture, jobID string, fee uint64, commits map[string]string) string {
	t.Helper()
	ids := make([]string, 0, len(commits))
	for id := range commits {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, jobID, strings.Join(ids, ",")))
	for _, id := range ids {
		key := jobID + "__" + id
		require.NoError(t, f.keeper.Commit.Set(f.ctx, key, types.Commit{JobId: key, ResultCommit: fixtureResultFor(key, commits[id]), AnswerHash: fixtureAnswerHash(key)}))
	}
	client := ssAddr20(t, f, "hp-cl-"+jobID)
	hpZero(t, f, client)
	require.NoError(t, gvSetJob(f, f.ctx, jobID, types.Job{JobId: jobID, Fee: fee, Client: client, State: "open"}))
	hpFund(f, fee)
	return client
}

func hpSame(ids ...string) map[string]string {
	out := map[string]string{}
	for _, id := range ids {
		out[id] = "1,2,3"
	}
	return out
}

// hpQueue is what the queue holds for a miner, and its entries.
func hpQueue(t *testing.T, f *fixture, id string) (uint64, []types.UnbondingEntry) {
	t.Helper()
	es, err := f.keeper.MinerUnbondingForTest(f.ctx, id)
	require.NoError(t, err)
	var sum uint64
	for _, e := range es {
		sum += e.Amount
	}
	return sum, es
}

func hpHalf(x uint64) uint64 { return x * hpBps / 10000 }

func hpBurned(f *fixture) uint64 { return f.bank.burned.AmountOf("udndr").Uint64() }

func hpTreasury(t *testing.T, f *fixture) uint64 {
	t.Helper()
	pools, _ := f.keeper.Pools.Get(f.ctx)
	return pools.Treasury
}

// hpBacked checks the module balance identity: the module holds every stake, the queue and the treasury,
// and nothing else is owed on these benches (jobsSurplus, accounting_invariant_test.go, finds no surplus).
func hpBacked(t *testing.T, f *fixture) {
	t.Helper()
	holdings, err := f.keeper.ModuleStakeHoldingsForTest(f.ctx)
	require.NoError(t, err)
	require.Equal(t, moduleUdndr(f), holdings+hpTreasury(t, f), "module = stakes + queue + treasury")
	surplus, err := jobsSurplus(f.ctx, f.keeper, math.NewIntFromUint64(moduleUdndr(f)))
	require.NoError(t, err)
	require.True(t, surplus.IsZero(), "the module holds exactly what it owes, surplus %s", surplus)
}

// hpHeldEntry checks one held entry: the amount, the payee as recipient, the height and the completion time.
func hpHeldEntry(t *testing.T, e types.UnbondingEntry, amt uint64, payee string, now int64) {
	t.Helper()
	require.True(t, e.Held, "marked held")
	require.Equal(t, amt, e.Amount)
	require.Equal(t, payee, e.Recipient, "the held part is owed to the payee")
	require.Equal(t, hpHeight, e.CreationHeight)
	require.Equal(t, now+hpHold, e.CompletionTime, "held for held_pay_seconds")
}

// The launch schedule holds the pay of a miner without stake. Its required stake is 0 for the 30 days
// (entry_stake_udndr 0 until ramp_start_time), so a criterion read on the required stake would hold
// nothing; the held pay reads min_stake, the stake the phase waives. One udndr staked does not escape it.
func TestHeldPayLaunchScheduleHoldsAMinerWithoutStake(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	day1, last := hpGenesis+hpDay, hpGenesis+30*hpDay-1
	require.Equal(t, uint64(0), keeper.RequiredStakeForTest(p, day1), "the schedule asks no stake for 30 days")
	for _, s := range []uint64{0, 1, 30*dndr - 1} {
		require.Equal(t, uint64(500), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: s}, 1000, day1), "stake %d on day 1", s)
		require.Equal(t, uint64(500), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: s}, 1000, last), "stake %d on the last second", s)
	}
	require.Equal(t, uint64(0), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: 30 * dndr}, 1000, day1), "at min_stake nothing is held")
	require.Equal(t, uint64(0), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: 0}, 1000, last+1), "the phase ends by itself")
	require.Equal(t, uint64(499), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: 0}, 999, day1), "the floor of half")
}

// Site msg_server_payout.go::Payout.
func TestHeldPayPayoutSite(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	pa := hpMiner(t, f, "ma", 0)
	pb := hpMiner(t, f, "mb", 10*dndr) // staked, below min_stake: held too
	pc := hpMiner(t, f, "mc", 30*dndr) // at min_stake: paid in full
	const fee = uint64(10_001)
	client := hpJob(t, f, "jP", fee, hpSame("ma", "mb", "mc"))
	_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "jP"})
	require.NoError(t, err)

	burn := fee * p.FeeBurnBps / 10000
	per := (fee - burn) / 3
	held := hpHalf(per)
	require.Equal(t, per-held, ssBal(t, f, pa))
	require.Equal(t, per-held, ssBal(t, f, pb))
	require.Equal(t, per, ssBal(t, f, pc))
	qa, ea := hpQueue(t, f, "ma")
	qb, eb := hpQueue(t, f, "mb")
	qc, _ := hpQueue(t, f, "mc")
	require.Len(t, ea, 1)
	require.Len(t, eb, 1)
	hpHeldEntry(t, ea[0], held, pa, hpGenesis+hpDay)
	hpHeldEntry(t, eb[0], held, pb, hpGenesis+hpDay)
	require.Zero(t, qc)
	// The fee splits into paid, held, burned and refunded, to the unit.
	paid := ssBal(t, f, pa) + ssBal(t, f, pb) + ssBal(t, f, pc)
	require.Equal(t, fee, paid+qa+qb+hpBurned(f)+ssBal(t, f, client))
	hpBacked(t, f)
}

// Site msg_server_settle_pay.go::SettlePay: the client pays from its wallet, and the held part goes from the
// client into the module.
func TestHeldPaySettlePaySite(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	pays := map[string]string{"sa": hpMiner(t, f, "sa", 0), "sb": hpMiner(t, f, "sb", 0), "sc": hpMiner(t, f, "sc", 0)}
	client := hpJob(t, f, "jS", 0, hpSame("sa", "sb", "sc"))
	const amount = uint64(3001)
	cbz, err := f.addressCodec.StringToBytes(client)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(cbz), hpCoins(amount))
	moduleBefore := moduleUdndr(f)
	_, err = srv.SettlePay(f.ctx, &types.MsgSettlePay{Creator: client, JobId: "jS", Amount: amount})
	require.NoError(t, err)

	var paid, queued uint64
	for id, payee := range pays {
		share := amount / 3
		if id == "sa" {
			share += amount % 3 // the remainder goes to the first winner
		}
		require.Equal(t, share-hpHalf(share), ssBal(t, f, payee), "miner %s", id)
		q, es := hpQueue(t, f, id)
		require.Len(t, es, 1, "miner %s", id)
		hpHeldEntry(t, es[0], hpHalf(share), payee, hpGenesis+hpDay)
		paid += ssBal(t, f, payee)
		queued += q
	}
	require.Zero(t, ssBal(t, f, client))
	require.Equal(t, amount, paid+queued, "the client paid the payees and the queue, nothing else")
	require.Equal(t, moduleBefore+queued, moduleUdndr(f), "the held part is in the module")
	hpBacked(t, f)
}

// The site of the redundant semantic settlement (SettleSemantic in verification_mode 0) is retired since G154: it
// pays nobody (g154_sealed_embedding_test.go::TestG154RedundantSemanticSettlementIsRetired).

// Sites msg_server_settle_semantic.go::settleOptimistic (the immediate part) and antievasion.go::releaseHeld
// (the audit retention released at finality): each pay is held on its own.
func TestHeldPayOptimisticSites(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	p := hpSet(t, f, func(p *types.Params) { p.VerificationMode, p.AuditSampleBps, p.HoldBps = 1, 1000, 5000 })
	srv := keeper.NewMsgServerImpl(f.keeper)
	pp := hpMiner(t, f, "op", 0)
	const fee = uint64(100_001)
	hpJob(t, f, "jO", fee, map[string]string{"op": "1,2,3"})
	_, err := srv.SettleSemantic(f.ctx, &types.MsgSettleSemantic{Creator: ssAddr20(t, f, "hp-any"), JobId: "jO"})
	require.NoError(t, err)

	burn := fee * p.FeeBurnBps / 10000
	cut := fee * p.ProtocolFeeBps / 10000
	judges := fee * p.JudgeShareBps / 10000
	minerNet := fee - burn - cut - judges
	retained := minerNet * p.HoldBps / 10000
	immediate := minerNet - retained
	require.Equal(t, immediate-hpHalf(immediate), ssBal(t, f, pp), "the immediate part is held like any pay")
	q, es := hpQueue(t, f, "op")
	require.Len(t, es, 1)
	hpHeldEntry(t, es[0], hpHalf(immediate), pp, hpGenesis+hpDay)
	hf, err := f.keeper.HeldFee.Get(f.ctx, "jO")
	require.NoError(t, err)
	require.Equal(t, retained, hf, "the audit retention is not touched by the held pay")
	require.Equal(t, immediate, ssBal(t, f, pp)+q)

	job, err := f.keeper.Job.Get(f.ctx, "jO")
	require.NoError(t, err)
	// Finality a slice of the hold later (held_pay_seconds / 48 = 25 200 s), so that the released part is an
	// entry of its own rather than joined to the first (held_pay.go::queueHeldPay).
	at(f, hpHeight, hpGenesis+hpDay+25_200)
	f.keeper.ReleaseHeldForTest(f.ctx, &job)
	has, err := f.keeper.HeldFee.Has(f.ctx, "jO")
	require.NoError(t, err)
	require.False(t, has, "released")
	require.Equal(t, immediate-hpHalf(immediate)+retained-hpHalf(retained), ssBal(t, f, pp), "the released retention is held like any pay")
	q, es = hpQueue(t, f, "op")
	require.Len(t, es, 2)
	hpHeldEntry(t, es[1], hpHalf(retained), pp, hpGenesis+hpDay+25_200)
	require.Equal(t, minerNet, ssBal(t, f, pp)+q, "the miner's part is paid or held, nothing else")
}

// The held pay needs the params. SettlePay refuses when they cannot be read, and moves nothing (fail closed).
func TestHeldPaySettlePayRefusesUnreadableParams(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	pays := []string{hpMiner(t, f, "ua", 0), hpMiner(t, f, "ub", 0), hpMiner(t, f, "uc", 0)}
	client := hpJob(t, f, "jU", 0, hpSame("ua", "ub", "uc"))
	cbz, err := f.addressCodec.StringToBytes(client)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(cbz), hpCoins(3000))
	require.NoError(t, f.keeper.Params.Remove(f.ctx))
	_, err = srv.SettlePay(f.ctx, &types.MsgSettlePay{Creator: client, JobId: "jU", Amount: 3000})
	require.ErrorContains(t, err, "params unreadable")
	require.Equal(t, uint64(3000), ssBal(t, f, client))
	for _, payee := range pays {
		require.Zero(t, ssBal(t, f, payee))
	}
}

// releaseHeld leaves the retention owed, queued for a retry, while the params cannot be read; the retry then
// pays it with its share held.
func TestHeldPayReleaseWaitsForReadableParams(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	pp := hpMiner(t, f, "rp", 0)
	job := types.Job{JobId: "jH", State: "open+paid+optimistic+resolved", MinerId: "rp", Fee: 100_000}
	require.NoError(t, gvSetJob(f, f.ctx, "jH", job))
	const retained = uint64(50_001)
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jH", retained))
	hpFund(f, retained)
	require.NoError(t, f.keeper.Params.Remove(f.ctx))
	f.keeper.ReleaseHeldForTest(f.ctx, &job)
	require.Zero(t, ssBal(t, f, pp))
	hf, err := f.keeper.HeldFee.Get(f.ctx, "jH")
	require.NoError(t, err)
	require.Equal(t, retained, hf, "still owed")
	pending, err := f.keeper.PendingHeldRelease.Has(f.ctx, "jH")
	require.NoError(t, err)
	require.True(t, pending, "queued for a retry")

	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	f.keeper.ReleaseHeldForTest(f.ctx, &job)
	require.Equal(t, retained-hpHalf(retained), ssBal(t, f, pp))
	q, es := hpQueue(t, f, "rp")
	require.Len(t, es, 1)
	require.Equal(t, hpHalf(retained), q)
}

// Nothing is held from a miner at min_stake, after the phase ended by itself, or with the phase off.
func TestHeldPayNothingHeldAtMinStakeOrOutsideThePhase(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stake uint64
		setup func(t *testing.T, f *fixture)
	}{
		{"at min_stake", 30 * dndr, func(*testing.T, *fixture) {}},
		{"after end_time", 0, func(t *testing.T, f *fixture) { at(f, hpHeight, hpGenesis+30*hpDay) }},
		{"phase off", 0, func(t *testing.T, f *fixture) { hpSet(t, f, func(p *types.Params) { p.OpenPhase.Enabled = false }) }},
		{"held_pay_bps 0", 0, func(t *testing.T, f *fixture) { hpSet(t, f, func(p *types.Params) { p.OpenPhase.HeldPayBps = 0 }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			p := hpLaunch(t, f)
			tc.setup(t, f)
			srv := keeper.NewMsgServerImpl(f.keeper)
			pays := []string{hpMiner(t, f, "na", tc.stake), hpMiner(t, f, "nb", tc.stake), hpMiner(t, f, "nc", tc.stake)}
			const fee = uint64(10_001)
			hpJob(t, f, "jN", fee, hpSame("na", "nb", "nc"))
			_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "jN"})
			require.NoError(t, err)
			per := (fee - fee*p.FeeBurnBps/10000) / 3
			for i, id := range []string{"na", "nb", "nc"} {
				require.Equal(t, per, ssBal(t, f, pays[i]), "miner %s paid in full", id)
				q, _ := hpQueue(t, f, id)
				require.Zero(t, q, "miner %s: nothing held", id)
			}
			hpBacked(t, f)
		})
	}
}
