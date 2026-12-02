package app

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The held pay of the open phase (G120) on the application itself.

// With the application's own keepers: x/bank lets an account pay fee_collector (SendCoins, the SettlePay send)
// and refuses the module send matureUnbonding makes to it, so the jobs message server refuses fee_collector as
// an operator, the payee of a miner without a payout address, as it refuses it as a payout address.
func TestHeldPayAppBlockedPayee(t *testing.T) {
	state, validators, actors, _ := sanctionGenesis(t)
	c := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	defer c.app.Close()
	ctx := c.headCtx()
	fc := authtypes.NewModuleAddress(authtypes.FeeCollectorName)
	fcStr, err := c.app.AuthKeeper.AddressCodec().BytesToString(fc)
	require.NoError(t, err)
	srv := jobskeeper.NewMsgServerImpl(c.app.JobsKeeper)
	a := actors[0]
	_, err = srv.CreateMiner(ctx, &jobstypes.MsgCreateMiner{Creator: a.address, Operator: a.address, MinerId: a.id, Stake: 100_000, EncPubkey: testEncPubkey})
	require.NoError(t, err)
	_, pErr := srv.UpdateMiner(ctx, &jobstypes.MsgUpdateMiner{Creator: a.address, MinerId: a.id, PayoutAddress: fcStr})
	_, oErr := srv.UpdateMiner(ctx, &jobstypes.MsgUpdateMiner{Creator: a.address, MinerId: a.id, Operator: fcStr})
	m, err := c.app.JobsKeeper.Miner.Get(ctx, a.id)
	require.NoError(t, err)
	t.Logf("payout=fee_collector err=%v ; operator=fee_collector err=%v ; stored operator=%s payee=%s", pErr, oErr, m.Operator, jobskeeper.PayeeOf(m))
	require.Error(t, pErr, "the payout address refuses a module account")
	require.ErrorContains(t, oErr, "module fee_collector", "the operator refuses it as well")
	require.Equal(t, a.address, jobskeeper.PayeeOf(m), "the payee is unchanged")
	one := sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(1)))
	sErr := c.app.BankKeeper.SendCoins(ctx, sdk.AccAddress(actors[1].key.PubKey().Address()), fc, one)
	mErr := c.app.BankKeeper.SendCoinsFromModuleToAccount(ctx, jobstypes.ModuleName, fc, one)
	t.Logf("blocked=%v SendCoins(account->fee_collector) err=%v ; SendCoinsFromModuleToAccount(jobs->fee_collector) err=%v",
		c.app.BankKeeper.BlockedAddr(fc), sErr, mErr)
	require.NoError(t, sErr)
	require.ErrorContains(t, mErr, "is not allowed to receive funds")
}

// The sanction replay (two nodes, the same signed blocks, AppHash compared at every block) with the open phase
// armed, so that the pays of the scenario are held in part, a conviction forfeits held pay, a release is held,
// and held entries mature or wait in the end blocker.
func TestHeldPayAppReplayAppHashes(t *testing.T) {
	state, validators, actors, byID := sanctionGenesis(t)
	a := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	b := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	defer a.app.Close()
	defer b.app.Close()
	sanctionCompare(t, a, b, 1, a.app.LastCommitID().Hash, b.app.LastCommitID().Hash)
	hpAppHeldScenario(t, a, b, actors, byID, sanctionBlock)
}

func hpAppHeldCount(t *testing.T, c *guardChain) (int, uint64) {
	t.Helper()
	n, sum := 0, uint64(0)
	require.NoError(t, c.app.JobsKeeper.UnbondingQueue.Walk(c.headCtx(), nil, func(_ uint64, e jobstypes.UnbondingEntry) (bool, error) {
		if e.Held {
			n++
			sum += e.Amount
		}
		return false, nil
	}))
	return n, sum
}

func hpAppHeldScenario(t *testing.T, a, b *guardChain, actors []sanctionActor, byID map[string]sanctionActor,
	block func(*testing.T, *guardChain, *guardChain, ...sanctionMessage)) {
	t.Helper()
	// The redundant set the bench was written on (redundant_params_fixture_test.go::appRedundant): since G160 the
	// default is optimistic and Validate refuses mode 0, so the set is written with Params.Set.
	p := appRedundantParams()
	p.CommitteeRevealDelay = 1
	p.CommitteeSeedSource = 1
	p.DisputeWindow = 2
	p.AuditResolveTimeout = 5
	p.DisputeBond = 1000
	p.JobExpiryBlocks = 100
	p.HoldBps = 10000
	p.AuditSampleBps = 10000
	end := guardStart.Unix() + 30*24*3600
	p.MinStake = 30_000_000
	p.OpenPhase = &jobstypes.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0, RampStartTime: end, RampEndTime: end,
		EndTime: end, HeldPayBps: 5000, HeldPaySeconds: 30, HeldPayToStake: true}
	setParams := func() {
		appRequireSettable(t, p)
		for _, c := range []*guardChain{a, b} {
			require.NoError(t, c.app.JobsKeeper.Params.Set(c.headCtx(), p))
		}
	}
	setParams()
	client := actors[20]
	var messages []sanctionMessage
	for _, miner := range actors[:20] {
		messages = append(messages, sanctionMessage{miner, &jobstypes.MsgCreateMiner{Creator: miner.address, Operator: miner.address, MinerId: miner.id, Stake: 100_000, EncPubkey: testEncPubkey}})
		messages = append(messages, sanctionMessage{miner, &jobstypes.MsgDeclareJudge{Creator: miner.address, MinerId: miner.id, Judge: true}})
	}
	block(t, a, b, messages...)
	open := func(ids ...string) {
		messages = nil
		for _, id := range ids {
			messages = append(messages, sanctionMessage{client, &jobstypes.MsgOpenJob{Creator: client.address, JobId: id, Fee: 1000}})
		}
		block(t, a, b, messages...)
	}
	members := func(id string) []string {
		q, err := jobskeeper.NewQueryServerImpl(a.app.JobsKeeper).AssignedCommittee(a.headCtx(), &jobstypes.QueryAssignedCommitteeRequest{JobId: id})
		require.NoError(t, err)
		return q.Members
	}
	commit := func(id, mid, result string) sanctionMessage {
		miner := byID[mid]
		return sanctionMessage{miner, &jobstypes.MsgCreateCommit{Creator: miner.address, JobId: id + "__" + mid, ResultCommit: appResultFor(id+"__"+mid, result), AnswerHash: appAnswerHashFor(id + "__" + mid)}}
	}
	job := func(c *guardChain, id string) jobstypes.Job {
		j, err := c.app.JobsKeeper.Job.Get(c.headCtx(), id)
		require.NoError(t, err)
		return j
	}
	// The redundant settlement that still slashes since G154, as in sanction_replay_test.go::sanctionScenario:
	// msg_server_finalize_job.go::FinalizeJob convicts the outlier, msg_server_payout.go::Payout pays the majority.
	open("restitution")
	block(t, a, b)
	work := members("restitution")
	require.Len(t, work, 3)
	block(t, a, b, commit("restitution", work[0], "1,0"), commit("restitution", work[1], "1,0"), commit("restitution", work[2], "0,1"))
	block(t, a, b, sanctionMessage{client, &jobstypes.MsgFinalizeJob{Creator: client.address, JobId: "restitution"}})
	block(t, a, b, sanctionMessage{client, &jobstypes.MsgPayout{Creator: client.address, JobId: "restitution"}})
	n1, s1 := hpAppHeldCount(t, a)
	t.Logf("held after the redundant settlement: entries=%d sum=%d", n1, s1)
	require.Positive(t, n1, "the winners' pay is held in part")
	block(t, a, b, sanctionMessage{client, &jobstypes.MsgDisputeVerdict{Creator: client.address, JobId: "restitution"}})
	_, err := a.app.JobsKeeper.AuditCommittee.Get(a.headCtx(), "restitution__redo")
	require.NoError(t, err)
	// The restitution is the authority's (sanction_replay_test.go::sanctionResolve): G154 took it out of
	// msg_server_adjudicate.go::AdjudicateDispute, which judges an optimistic primary only.
	sanctionResolve(t, a, b, "restitution", true)
	block(t, a, b)
	n2, s2 := hpAppHeldCount(t, a)
	t.Logf("held after the restitution: state=%q entries=%d sum=%d", job(a, "restitution").State, n2, s2)
	p.VerificationMode = 1
	setParams()
	open("conviction", "vindication", "expiry")
	block(t, a, b)
	messages = nil
	for _, id := range []string{"conviction", "vindication"} {
		primary := members(id)[0]
		messages = append(messages, commit(id, primary, "1,2,3"))
	}
	block(t, a, b, messages...)
	block(t, a, b, sanctionMessage{client, &jobstypes.MsgSettleSemantic{Creator: client.address, JobId: "conviction"}}, sanctionMessage{client, &jobstypes.MsgSettleSemantic{Creator: client.address, JobId: "vindication"}})
	block(t, a, b)
	messages = nil
	for _, id := range []string{"conviction", "vindication"} {
		jury, err := a.app.JobsKeeper.AuditCommittee.Get(a.headCtx(), id)
		require.NoError(t, err)
		verdict := "0"
		if id == "vindication" {
			verdict = "1"
		}
		for _, mid := range strings.Split(jury, ",") {
			messages = append(messages, commit(id+"__verdict", mid, verdict))
		}
	}
	block(t, a, b, messages...)
	deadline := job(a, "conviction").DisputeHeight + int64(p.AuditResolveTimeout)
	for a.app.LastBlockHeight() < deadline {
		block(t, a, b)
	}
	n3, s3 := hpAppHeldCount(t, a)
	t.Logf("held after the audits: conviction=%q vindication=%q entries=%d sum=%d",
		job(a, "conviction").State, job(a, "vindication").State, n3, s3)
	for !strings.Contains(job(a, "expiry").State, "expired") {
		require.Less(t, a.app.LastBlockHeight(), int64(120))
		block(t, a, b)
	}
	seqA, err := a.app.JobsKeeper.UnbondingSeq.Peek(a.headCtx())
	require.NoError(t, err)
	n4, s4 := hpAppHeldCount(t, a)
	nb, sb := hpAppHeldCount(t, b)
	t.Logf("end height=%d entries_ever=%d held_now=%d sum=%d (node b: %d, %d)", a.app.LastBlockHeight(), seqA, n4, s4, nb, sb)
	require.Equal(t, n4, nb)
	require.Equal(t, s4, sb)
}

// hpAppQueue is the miner's entries in the queue of a node, held or not, by completion time then sequence.
func hpAppQueue(t *testing.T, c *guardChain, id string, held bool) []jobstypes.UnbondingEntry {
	t.Helper()
	var out []jobstypes.UnbondingEntry
	require.NoError(t, c.app.JobsKeeper.UnbondingQueue.Walk(c.headCtx(), nil, func(_ uint64, e jobstypes.UnbondingEntry) (bool, error) {
		if e.MinerId == id && e.Held == held {
			out = append(out, e)
		}
		return false, nil
	}))
	slices.SortFunc(out, func(x, y jobstypes.UnbondingEntry) int {
		if x.CompletionTime != y.CompletionTime {
			return int(x.CompletionTime - y.CompletionTime)
		}
		return int(x.Seq) - int(y.Seq)
	})
	return out
}

// N1 and N4 of the consensus review on the application, two nodes comparing their AppHash at every block. The miners
// answer jobs; a miner is paid by two of them an hour apart while a third it answered stays unpaid, so that the end
// blocker keeps its held entries (held_pay.go::keepHeld). Its first entry comes due at a whole hour behind 220
// withdrawals due a second earlier, more than one end block handles (stake_queue.go::unbondingMaxPerBlock): it is
// kept in the next block, where it finds nothing at the next whole hour (heldAt), and waits there. Its second entry
// comes due in a later block and joins it there through the held index. Then the third job is paid, which ends the
// obligations: that pay joins the kept entry, of its slice (newestHeld), and every entry matures.
func TestHeldPayAppKeptJoinReplayAppHashes(t *testing.T) {
	state, validators, actors, byID := sanctionGenesis(t)
	a := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	b := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	defer a.app.Close()
	defer b.app.Close()
	sanctionCompare(t, a, b, 1, a.app.LastCommitID().Hash, b.app.LastCommitID().Hash)
	start := guardStart.Unix() // a whole hour: with a hold of an hour, the slices are the clock hours
	const withdrawals, jobs = 11, 24
	// The redundant set the bench was written on (redundant_params_fixture_test.go::appRedundant): since G160 the
	// default is optimistic and Validate refuses mode 0, so the set is written with Params.Set.
	p := appRedundantParams()
	p.CommitteeRevealDelay = 1
	p.CommitteeSeedSource = 1
	p.DisputeWindow = 2
	p.AuditResolveTimeout = 5
	p.DisputeBond = 1000
	p.JobExpiryBlocks = 100
	p.MinStake = 30_000_000
	end := start + 30*24*3600
	p.OpenPhase = &jobstypes.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0, RampStartTime: end, RampEndTime: end,
		EndTime: end, HeldPayBps: 5000, HeldPaySeconds: 3600, HeldPayToStake: true}
	sp := p.StakeOrZero()
	sp.MaxUnbondingEntries = withdrawals + 1
	sp.UnbondingSeconds = 3399 // queued at start+3800, due at start+7199, a second before the whole hour
	p.Stake = &sp
	appRequireSettable(t, p)
	for _, c := range []*guardChain{a, b} {
		require.NoError(t, c.app.JobsKeeper.Params.Set(c.headCtx(), p))
	}
	block := func(offset int64, messages ...sanctionMessage) {
		t.Helper()
		sanctionBlockAt(t, a, b, time.Unix(start+offset, 0).UTC(), messages...)
	}
	client, miners := actors[20], actors[:20]
	var messages []sanctionMessage
	for _, m := range miners {
		messages = append(messages, sanctionMessage{m, &jobstypes.MsgCreateMiner{Creator: m.address, Operator: m.address, MinerId: m.id, Stake: 100_000, EncPubkey: testEncPubkey}})
	}
	block(1, messages...)
	messages = nil
	for i := 0; i < jobs; i++ {
		messages = append(messages, sanctionMessage{client, &jobstypes.MsgOpenJob{Creator: client.address, JobId: fmt.Sprintf("kj%02d", i), Fee: 1000}})
	}
	block(2, messages...)
	block(3)
	committees := map[string][]string{}
	seats := map[string]int{}
	messages = nil
	for i := 0; i < jobs; i++ {
		id := fmt.Sprintf("kj%02d", i)
		q, err := jobskeeper.NewQueryServerImpl(a.app.JobsKeeper).AssignedCommittee(a.headCtx(), &jobstypes.QueryAssignedCommitteeRequest{JobId: id})
		require.NoError(t, err)
		require.Len(t, q.Members, 3)
		committees[id] = q.Members
		for _, mid := range q.Members {
			seats[mid]++
			messages = append(messages, sanctionMessage{byID[mid], &jobstypes.MsgCreateCommit{Creator: byID[mid].address, JobId: id + "__" + mid, ResultCommit: appEmbeddingHashOf("1,2,3"), AnswerHash: appTestAnswerHash}})
		}
	}
	block(4, messages...)
	// The miner of the most seats answers a job of each group: the first pays, the second pays an hour later, the
	// third stays unpaid until the end. The other jobs go to the groups in turn. A job is paid by the raw settlement
	// of verification_mode 0, msg_server_payout.go::Payout, on its three equal commits (G154 retired the one by
	// cosine): each member is paid a third of the fee less the burn, the split the retired settlement paid.
	x := miners[0].id
	for _, m := range miners {
		if seats[m.id] > seats[x] {
			x = m.id
		}
	}
	require.GreaterOrEqual(t, seats[x], 3)
	var groups [3][]sanctionMessage
	placed := 0
	for i := 0; i < jobs; i++ {
		id := fmt.Sprintf("kj%02d", i)
		g := i % 3
		if slices.Contains(committees[id], x) && placed < 3 {
			g, placed = placed, placed+1
		}
		groups[g] = append(groups[g], sanctionMessage{client, &jobstypes.MsgPayout{Creator: client.address, JobId: id}})
	}
	block(3000, groups[0]...) // held entries due at start+6600
	block(3700, groups[1]...) // due at start+7300, in the next slice: an entry apart
	xs := hpAppQueue(t, a, x, true)
	require.Len(t, xs, 2)
	require.Equal(t, start+6600, xs[0].CompletionTime)
	require.Equal(t, start+7300, xs[1].CompletionTime)
	both := xs[0].Amount + xs[1].Amount
	messages = nil
	for _, m := range miners {
		for j := 0; j < withdrawals; j++ {
			messages = append(messages, sanctionMessage{m, &jobstypes.MsgUnbondStake{Creator: m.address, MinerId: m.id, Amount: 1000}})
		}
	}
	block(3800, messages...)
	block(6700) // the first entry is due: x is obligated, it waits at the whole hour
	xs = hpAppQueue(t, a, x, true)
	require.Equal(t, []int64{start + 7200, start + 7300}, []int64{xs[0].CompletionTime, xs[1].CompletionTime})
	block(7200)
	due := 0
	require.NoError(t, a.app.JobsKeeper.UnbondingQueue.Walk(a.headCtx(), nil, func(_ uint64, e jobstypes.UnbondingEntry) (bool, error) {
		if e.CompletionTime <= start+7200 {
			due++
		}
		return false, nil
	}))
	t.Logf("after the first end block of the whole hour: %d entries still due", due)
	require.Positive(t, due, "more entries were due than one end block handles")
	require.Equal(t, start+7200, hpAppQueue(t, a, x, true)[0].CompletionTime, "x's entry waits behind the withdrawals")
	block(7201)
	xs = hpAppQueue(t, a, x, true)
	require.Equal(t, []int64{start + 7300, start + 10800}, []int64{xs[0].CompletionTime, xs[1].CompletionTime},
		"kept in the next block, alone at the next whole hour")
	block(7400)
	xs = hpAppQueue(t, a, x, true)
	t.Logf("x=%s seats=%d held entries after the join: %d, amount %d of %d", x, seats[x], len(xs), xs[0].Amount, both)
	require.Len(t, xs, 1, "the second entry, kept in a later block, joined the first at the whole hour")
	require.Equal(t, start+10800, xs[0].CompletionTime)
	require.Equal(t, both, xs[0].Amount, "both parts, to the unit")
	m, err := a.app.JobsKeeper.Miner.Get(a.headCtx(), x)
	require.NoError(t, err)
	stake := m.Stake
	block(10000, groups[2]...) // the obligations end; the last pay joins x's entry, of its slice
	xs = hpAppQueue(t, a, x, true)
	require.Len(t, xs, 1)
	require.Equal(t, start+13600, xs[0].CompletionTime, "the joined entry now waits for the hold of its last pay")
	require.Greater(t, xs[0].Amount, both)
	last := xs[0].Amount
	block(10800)
	for i := int64(0); i < 4; i++ {
		block(13700 + 10*i)
	}
	m, err = a.app.JobsKeeper.Miner.Get(a.headCtx(), x)
	require.NoError(t, err)
	require.Equal(t, stake+last, m.Stake, "the joined entry matures into the stake")
	for _, c := range []*guardChain{a, b} {
		total, err := c.app.JobsKeeper.UnbondingTotal(c.headCtx())
		require.NoError(t, err)
		n, _ := hpAppHeldCount(t, c)
		require.Zero(t, total, "every entry matured")
		require.Zero(t, n)
	}
}
