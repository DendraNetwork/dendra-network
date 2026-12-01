package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The welcome of R272, R273 and R275 played on a disposable chain: two nodes of the shipped application, every
// block compared (sanction_replay_test.go::sanctionBlockAt), on the stake and jury values of the mainnet table
// (dendra/onchain-staging/mainnet-genesis-table.json) and the dates its decide texts give: the ramp starts at
// genesis + 30 days and the welcome ends with it at genesis + 60 days. The chain plays:
//   - newcomers with a fresh key, whose account the account service opens with 1 udndr, registering at the
//     required stake of the moment, 0, with no fee, drawn for work and for juries during the welcome;
//   - juries of judges without stake that convict a cheater and vindicate an honest primary;
//   - a presence epoch that holds half of every welcomed judge's seat pay, a judge then convicted that loses
//     it, and the held part of another that matures to its wallet;
//   - free identities beside six judges at the miner's minimum, which do not take every seat;
//   - the required stake at day 45 (10 DNDR for a miner, 5 for a judge), an identity at 15 DNDR drawn for work
//     that day, and no longer at day 59;
//   - after the welcome, a judge alone at 10 DNDR never drawn for work and still seated on juries, and a
//     miner convicted under 20 DNDR that works again only once it completes its stake.
//
// Two seams, both said where they apply: the block's random seed is set as the sanction replays set it, and
// audit_sample_bps is 10000 so that every settled job is audited (the table's newcomer_audit_bps already audits
// every newcomer's job). The phase lengths are the table's divided by sanctionSealedPhaseDivisor.

const (
	wcDay        = int64(86_400)
	wcNewcomers  = 18
	wcStaked     = 6
	wcFee        = uint64(500_000)
	wcJobsPerRun = 24
)

// wcGenesis is sanctionGenesis with actors that can stake: ten of 100 DNDR, the client among them. The
// newcomers are not in it: they arrive with a fresh key and no account.
func wcGenesis(t *testing.T) ([]byte, *cmttypes.ValidatorSet, []sanctionActor, map[string]sanctionActor) {
	t.Helper()
	state, validators := guardGenesis(t)
	codecApp := newGuardApp(t, dbm.NewMemDB())
	defer codecApp.Close()
	var genesis map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &genesis))
	var auth authtypes.GenesisState
	codecApp.AppCodec().MustUnmarshalJSON(genesis[authtypes.ModuleName], &auth)
	var bank banktypes.GenesisState
	codecApp.AppCodec().MustUnmarshalJSON(genesis[banktypes.ModuleName], &bank)
	actors := make([]sanctionActor, 10)
	byID := map[string]sanctionActor{}
	for i := range actors {
		key := secp256k1.GenPrivKey()
		addr := sdk.AccAddress(key.PubKey().Address())
		id, err := jobstypes.DeriveMinerID(addr)
		require.NoError(t, err)
		actors[i] = sanctionActor{key: key, address: addr.String(), id: id}
		byID[id] = actors[i]
		account, err := codectypes.NewAnyWithValue(authtypes.NewBaseAccount(addr, key.PubKey(), 0, 0))
		require.NoError(t, err)
		auth.Accounts = append(auth.Accounts, account)
		coins := sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.NewInt(100_000_000)))
		bank.Balances = append(bank.Balances, banktypes.Balance{Address: addr.String(), Coins: coins})
		bank.Supply = bank.Supply.Add(coins...)
	}
	genesis[authtypes.ModuleName] = codecApp.AppCodec().MustMarshalJSON(&auth)
	genesis[banktypes.ModuleName] = codecApp.AppCodec().MustMarshalJSON(&bank)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	return state, validators, actors, byID
}

// wcChain is the disposable chain: its clock runs one second per block from a day the test jumps to.
type wcChain struct {
	*sealedReplay
	base       time.Time
	baseHeight int64
	p          jobstypes.Params
}

func (c *wcChain) blockTime(height int64) time.Time {
	return c.base.Add(time.Duration(height-c.baseHeight) * time.Second)
}

// jump makes the next block the first of day `day` after genesis, plus `extra` seconds.
func (c *wcChain) jump(day, extra int64) {
	c.base = guardStart.Add(time.Duration(day*wcDay+extra) * time.Second)
	c.baseHeight = c.a.app.LastBlockHeight() + 1
	c.block(c.t, c.a, c.b)
}

func (c *wcChain) required(role jobstypes.StakeRole) *jobstypes.QueryRequiredStakeResponse {
	c.t.Helper()
	// The query reads the time of the block it is served at (keeper/stake.go::blockUnix): the head's.
	now := c.blockTime(c.a.app.LastBlockHeight())
	return sanctionAgree(c.t, c.nodes, "required stake", func(g *guardChain) *jobstypes.QueryRequiredStakeResponse {
		q, err := jobskeeper.NewQueryServerImpl(g.app.JobsKeeper).RequiredStake(g.headCtx().WithBlockTime(now), &jobstypes.QueryRequiredStakeRequest{Role: role})
		require.NoError(c.t, err)
		require.Equal(c.t, now.Unix(), q.AtTime, "the query answers for the head's time")
		return q
	})
}

// open opens n jobs named prefix-i in one block and returns, once their committees are drawn, the members of
// each, the primary first.
func (c *wcChain) open(prefix string, n int) map[string][]string {
	c.t.Helper()
	var msgs []sanctionMessage
	for i := 0; i < n; i++ {
		msgs = append(msgs, sanctionMessage{c.client, &jobstypes.MsgOpenJob{Creator: c.client.address, JobId: fmt.Sprintf("%s-%d", prefix, i), Fee: wcFee}})
	}
	c.block(c.t, c.a, c.b, msgs...)
	c.block(c.t, c.a, c.b)
	out := map[string][]string{}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s-%d", prefix, i)
		out[id] = sanctionAgree(c.t, c.nodes, "committee of "+id, func(g *guardChain) []string {
			q, err := jobskeeper.NewQueryServerImpl(g.app.JobsKeeper).AssignedCommittee(g.headCtx(), &jobstypes.QueryAssignedCommitteeRequest{JobId: id})
			require.NoError(c.t, err)
			return q.Members
		})
		require.NotEmpty(c.t, out[id], "%s has a committee", id)
	}
	return out
}

// audit has each primary commit and the client settle, lets the lottery draw the juries, and has every juror
// seal then reveal votes[id]. It returns the juries.
func (c *wcChain) audit(primary map[string]string, votes map[string]jobstypes.VerdictVote) map[string][]string {
	c.t.Helper()
	ids := slices.Sorted(maps.Keys(primary))
	var msgs []sanctionMessage
	for _, id := range ids {
		mid := primary[id]
		miner := c.byID[mid]
		msgs = append(msgs, sanctionMessage{miner, &jobstypes.MsgCreateCommit{Creator: miner.address, JobId: id + "__" + mid, ResultCommit: appEmbeddingHashOf("1,2,3"), AnswerHash: appTestAnswerHash}})
	}
	c.block(c.t, c.a, c.b, msgs...)
	msgs = nil
	for _, id := range ids {
		msgs = append(msgs, sanctionMessage{c.client, &jobstypes.MsgSettleSemantic{Creator: c.client.address, JobId: id}})
	}
	c.block(c.t, c.a, c.b, msgs...)
	c.block(c.t, c.a, c.b)
	juries := map[string][]string{}
	audit := jobstypes.JuryKind_JURY_KIND_AUDIT
	msgs = nil
	var end int64
	for _, id := range ids {
		juries[id] = c.jury(id)
		r := c.round(id)
		end = max(end, r.RevealEnd)
		for _, mid := range juries[id] {
			msgs = append(msgs, c.seal(audit, id, mid, 1, votes[id]))
		}
	}
	c.block(c.t, c.a, c.b, msgs...)
	var commitEnd int64
	for id := range primary {
		commitEnd = max(commitEnd, c.round(id).CommitEnd)
	}
	c.until(commitEnd)
	msgs = nil
	for _, id := range ids {
		for _, mid := range juries[id] {
			msgs = append(msgs, c.reveal(audit, id, mid, 1, votes[id]))
		}
	}
	c.block(c.t, c.a, c.b, msgs...)
	c.until(end)
	return juries
}

func (c *wcChain) treasury() uint64 {
	return sanctionAgree(c.t, c.nodes, "treasury", func(g *guardChain) uint64 {
		pools, err := g.app.JobsKeeper.Pools.Get(g.headCtx())
		if errors.Is(err, collections.ErrNotFound) {
			return 0 // no pool written yet: the treasury is empty
		}
		require.NoError(c.t, err)
		return pools.Treasury
	})
}

func (c *wcChain) stakeOf(mid string) uint64 {
	return sanctionAgree(c.t, c.nodes, "stake of "+mid, func(g *guardChain) uint64 { return c.stake(g, mid) })
}

// wcParams is the jobs params of the chain: the replay's sealed jury on the table's lengths divided by
// sanctionSealedPhaseDivisor, and the table's stake, welcome and registration values, the welcome's dates
// posed from guardStart as the table's decide texts pose them from genesis_time.
func wcParams(t *testing.T, tab sanctionTable) jobstypes.Params {
	t.Helper()
	p := appRedundantParams()
	p.VerificationMode = 1
	p.CommitteeRevealDelay = 1
	p.CommitteeSeedSource = 1
	p.DisputeWindow = 2
	p.AuditResolveTimeout = 5
	p.DisputeBond = 1000
	p.JobExpiryBlocks = 1_000_000
	p.HoldBps = tab.number(t, "jobs.params.hold_bps")
	p.AuditSampleBps = 10000 // seam: every settled job is audited
	p.SealedVerdicts = tab.flag(t, "jobs.params.sealed_verdicts")
	p.VerdictCommitBlocks = tab.number(t, "jobs.params.verdict_commit_blocks") / sanctionSealedPhaseDivisor
	p.VerdictRevealBlocks = tab.number(t, "jobs.params.verdict_reveal_blocks") / sanctionSealedPhaseDivisor
	p.AuditUnwindBlocks = tab.number(t, "jobs.params.audit_unwind_blocks") / sanctionSealedPhaseDivisor
	p.AuditMaxRounds = tab.number(t, "jobs.params.audit_max_rounds")
	p.AuditMinQuorum = tab.number(t, "jobs.params.audit_min_quorum")
	p.AuditCommitteeDrawSize = tab.number(t, "jobs.params.audit_committee_draw_size")
	p.UnwoundHonestPayBps = tab.number(t, "jobs.params.unwound_honest_pay_bps")
	p.SlashLeakBps = tab.number(t, "jobs.params.slash_leak_bps")
	mode, ok := jobstypes.JudgePayMode_value[tab.word(t, "jobs.params.judge_pay_mode")]
	require.True(t, ok)
	p.JudgePayMode = jobstypes.JudgePayMode(mode)
	p.JudgeShareBps = tab.number(t, "jobs.params.judge_share_bps")
	p.MinStake = tab.number(t, "jobs.params.min_stake")
	st := p.StakeOrZero()
	st.JudgeMinStakeUdndr = tab.number(t, "jobs.params.stake.judge_min_stake_udndr")
	st.ZeroStakeDrawWeightUdndr = tab.number(t, "jobs.params.stake.zero_stake_draw_weight_udndr")
	st.DrawCapUdndr = tab.number(t, "jobs.params.stake.draw_cap_udndr")
	st.JuryCapUdndr = tab.number(t, "jobs.params.stake.jury_cap_udndr")
	st.NewcomerSeconds = tab.number(t, "jobs.params.stake.newcomer_seconds")
	st.NewcomerMaxFeeUdndr = tab.number(t, "jobs.params.stake.newcomer_max_fee_udndr")
	st.NewcomerAuditBps = tab.number(t, "jobs.params.stake.newcomer_audit_bps")
	st.UnbondingSeconds = tab.number(t, "jobs.params.stake.unbonding_seconds")
	st.MaxUnbondingEntries = tab.number(t, "jobs.params.stake.max_unbonding_entries")
	p.Stake = &st
	g := guardStart.Unix()
	p.OpenPhase = &jobstypes.OpenPhaseParams{
		Enabled:                 tab.flag(t, "jobs.params.open_phase.enabled"),
		EntryStakeUdndr:         tab.number(t, "jobs.params.open_phase.entry_stake_udndr"),
		RampStartTime:           g + 30*wcDay,
		RampEndTime:             g + 60*wcDay,
		EndTime:                 g + 60*wcDay,
		HeldPayBps:              tab.number(t, "jobs.params.open_phase.held_pay_bps"),
		HeldPaySeconds:          tab.number(t, "jobs.params.open_phase.held_pay_seconds"),
		HeldPayToStake:          tab.flag(t, "jobs.params.open_phase.held_pay_to_stake"),
		PresenceFloorStakeUdndr: tab.number(t, "jobs.params.open_phase.presence_floor_stake_udndr"),
		JuryMinStakeUdndr:       tab.number(t, "jobs.params.open_phase.jury_min_stake_udndr"),
	}
	p.RegistrationCap = &jobstypes.RegistrationCapParams{
		Enabled:       tab.flag(t, "jobs.params.registration_cap.enabled"),
		WindowSeconds: tab.number(t, "jobs.params.registration_cap.window_seconds"),
		CapPerWindow:  tab.number(t, "jobs.params.registration_cap.cap_per_window"),
	}
	require.NoError(t, p.Validate())
	return p
}

func TestWelcomeChainOnTheMainnetTable(t *testing.T) {
	tab := sanctionMainnetTable(t)
	if tab == nil {
		t.Skip("the chain reads the mainnet table, and dendra/onchain-staging is not in this tree")
	}
	// The table's values this chain is about.
	require.Equal(t, uint64(20_000_000), tab.number(t, "jobs.params.min_stake"))
	require.Equal(t, uint64(10_000_000), tab.number(t, "jobs.params.stake.judge_min_stake_udndr"))
	require.Equal(t, uint64(5_000_000), tab.number(t, "jobs.params.stake.zero_stake_draw_weight_udndr"))
	require.Equal(t, uint64(0), tab.number(t, "jobs.params.open_phase.entry_stake_udndr"))
	require.Equal(t, uint64(5000), tab.number(t, "jobs.params.open_phase.held_pay_bps"))
	require.False(t, tab.flag(t, "jobs.params.open_phase.held_pay_to_stake"))

	state, validators, actors, byID := wcGenesis(t)
	a := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	b := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	defer a.app.Close()
	defer b.app.Close()
	c := &wcChain{base: guardStart, baseHeight: 1}
	c.sealedReplay = &sealedReplay{t: t, a: a, b: b, nodes: []*guardChain{a, b}, actors: actors, byID: byID, tab: tab,
		client: actors[9], chainID: a.app.ChainID()}
	c.sealedReplay.block = func(t *testing.T, a, b *guardChain, msgs ...sanctionMessage) {
		t.Helper()
		sanctionBlockAt(t, a, b, c.blockTime(a.app.LastBlockHeight()+1), msgs...)
	}
	c.p = wcParams(t, tab)
	raw, err := a.app.AppCodec().MarshalJSON(&c.p)
	require.NoError(t, err)
	require.NoError(t, checkMainnetJudges(raw), "the chain's jury is one a mainnet genesis accepts")
	c.jump(1, 0)
	c.setJobs(c.p)
	client := c.client

	// Day 1. The account service opens each newcomer's account with 1 udndr; the newcomer registers at the
	// required stake of the moment, 0, and declares itself a judge, paying nothing: its balance stays 1 udndr.
	for _, role := range []jobstypes.StakeRole{jobstypes.StakeRole_STAKE_ROLE_MINER, jobstypes.StakeRole_STAKE_ROLE_JUDGE, jobstypes.StakeRole_STAKE_ROLE_BOTH} {
		q := c.required(role)
		require.Zero(t, q.RequiredStakeUdndr, "%s: nothing to stake before the ramp", role)
		require.True(t, q.OpenPhaseActive)
	}
	newcomers := make([]sanctionActor, wcNewcomers)
	isNew := map[string]bool{}
	var sends []sanctionMessage
	for i := range newcomers {
		key := secp256k1.GenPrivKey()
		addr := sdk.AccAddress(key.PubKey().Address())
		id, err := jobstypes.DeriveMinerID(addr)
		require.NoError(t, err)
		require.Nil(t, a.app.AuthKeeper.GetAccount(a.headCtx(), addr), "a fresh key has no account")
		newcomers[i] = sanctionActor{key: key, address: addr.String(), id: id}
		byID[id] = newcomers[i]
		isNew[id] = true
		sends = append(sends, sanctionMessage{client, &banktypes.MsgSend{FromAddress: client.address, ToAddress: addr.String(),
			Amount: sdk.NewCoins(sdk.NewCoin("udndr", sdkmath.OneInt()))}})
	}
	c.block(t, a, b, sends...)
	var regs []sanctionMessage
	for _, n := range newcomers {
		regs = append(regs,
			sanctionMessage{n, &jobstypes.MsgCreateMiner{Creator: n.address, Operator: n.address, MinerId: n.id, Stake: 0, EncPubkey: testEncPubkey}},
			sanctionMessage{n, &jobstypes.MsgDeclareJudge{Creator: n.address, MinerId: n.id, Judge: true}})
	}
	c.block(t, a, b, regs...)
	for _, n := range newcomers {
		for i, g := range c.nodes {
			require.Equal(t, sdkmath.OneInt(), c.balance(g, n), "node %d: %s registered and declared itself a judge with no fee", i, n.id)
			require.Zero(t, c.stake(g, n.id))
			admitted, err := g.app.JobsKeeper.WelcomeAdmitted.Has(g.headCtx(), n.id)
			require.NoError(t, err)
			require.True(t, admitted, "node %d: %s takes a place in the registration cap", i, n.id)
		}
	}

	// A cheater and an honest primary, both newcomers at 0 DNDR, drawn for work; juries of judges without
	// stake convict the first and vindicate the second.
	committees := c.open("d1", 2)
	primary := map[string]string{}
	for id, m := range committees {
		require.True(t, isNew[m[0]], "%s: only newcomers are registered, so a newcomer at 0 DNDR is drawn", id)
		primary[id] = m[0]
	}
	cheat, honest := "d1-0", "d1-1"
	treasuryBefore := c.treasury()
	juries := c.audit(primary, map[string]jobstypes.VerdictVote{cheat: jobstypes.VerdictVote_VERDICT_VOTE_INVALID, honest: jobstypes.VerdictVote_VERDICT_VOTE_VALID})
	seated := map[string]int{}
	for id, jury := range juries {
		require.Len(t, jury, int(c.p.AuditCommitteeDrawSize), "%s: a full jury", id)
		for _, mid := range jury {
			require.True(t, isNew[mid], "%s: a juror without stake", id)
			require.Zero(t, c.stakeOf(mid))
			seated[mid]++
		}
	}
	for i, g := range c.nodes {
		require.Contains(t, c.job(g, cheat).State, "resolved+clawed+quorum", "node %d: the jury without stake convicts", i)
		require.Contains(t, c.job(g, honest).State, "resolved+vindicated+quorum", "node %d: and vindicates", i)
	}
	require.True(t, c.welcomesRevoked()[primary[cheat]], "the conviction withdraws the cheater's welcome")
	require.GreaterOrEqual(t, c.treasury(), treasuryBefore)

	// The presence epoch two blocks on pays the seats revealed; every juror is below the judge's minimum, so
	// half of its seat pay waits in x/jobs (x/emission/keeper/judge_pay.go::sendPayout, PayJudgeSeat).
	units := c.units()
	require.NotEmpty(t, units)
	e1 := uint64(a.app.LastBlockHeight() + 2)
	ep := c.presenceParams(e1)
	pj := c.p
	pj.AvailEpochBlocks = tab.number(t, "jobs.params.avail_epoch_blocks")
	pj.AvailDeadlineBlocks = tab.number(t, "jobs.params.avail_deadline_blocks")
	require.NoError(t, jobstypes.CheckPresenceCadence(pj, ep.EpochBlocks, ep.GPUPresencePaid()))
	c.p = pj
	c.setJobs(c.p)
	c.setEmission(ep)
	require.NotZero(t, c.judgeFees(), "premise: the vindicated job's share pays the judges")
	c.until(int64(e1))
	ep.EpochBlocks = 1 << 30
	c.setEmission(ep)
	require.Empty(t, c.units(), "the epoch takes every seat unit")
	heldSeat := map[string]uint64{}
	for mid := range units {
		heldSeat[mid] = c.heldOf(mid)
		require.NotZero(t, heldSeat[mid], "%s: half of a welcomed judge's seat pay is held", mid)
	}

	// A judge with held seat pay is drawn for work, cheats, and a jury without stake convicts it: the held seat
	// pay goes to the treasury.
	var judged string
	for round := 0; judged == ""; round++ {
		require.Less(t, round, 5, "premise: a judge with held seat pay is drawn as a primary")
		opened := c.open(fmt.Sprintf("d1j%d", round), 4)
		for _, id := range slices.Sorted(maps.Keys(opened)) {
			if m := opened[id]; judged == "" && heldSeat[m[0]] > 0 {
				judged, primary = m[0], map[string]string{id: m[0]}
			}
		}
	}
	var judgedJob string
	for id := range primary {
		judgedJob = id
	}
	treasuryBefore = c.treasury()
	juries = c.audit(primary, map[string]jobstypes.VerdictVote{judgedJob: jobstypes.VerdictVote_VERDICT_VOTE_INVALID})
	for _, mid := range juries[judgedJob] {
		require.Zero(t, c.stakeOf(mid), "a juror without stake")
	}
	for i, g := range c.nodes {
		require.Contains(t, c.job(g, judgedJob).State, "resolved+clawed+quorum", "node %d", i)
	}
	require.Zero(t, c.heldOf(judged), "the convicted judge loses its held seat pay")
	require.GreaterOrEqual(t, c.treasury(), treasuryBefore+heldSeat[judged], "to the treasury")

	// Day 2. Six judges at the miner's minimum, an identity at 15 DNDR and a judge alone at 10 DNDR join; on
	// the next jury the free identities do not take every seat, nor a stake majority of them.
	c.jump(2, 0)
	var joins []sanctionMessage
	stakes := map[string]uint64{}
	for i := 0; i < wcStaked; i++ {
		stakes[actors[i].id] = c.p.MinStake
	}
	at15, judgeAlone := actors[wcStaked], actors[wcStaked+1]
	stakes[at15.id] = 15_000_000
	stakes[judgeAlone.id] = 10_000_000
	for _, m := range actors[:wcStaked+2] {
		joins = append(joins,
			sanctionMessage{m, &jobstypes.MsgCreateMiner{Creator: m.address, Operator: m.address, MinerId: m.id, Stake: stakes[m.id], EncPubkey: testEncPubkey}},
			sanctionMessage{m, &jobstypes.MsgDeclareJudge{Creator: m.address, MinerId: m.id, Judge: true}})
	}
	c.block(t, a, b, joins...)
	var mixedJob string
	for id, m := range c.open("d2", 1) {
		mixedJob, primary = id, map[string]string{id: m[0]}
	}
	juries = c.audit(primary, map[string]jobstypes.VerdictVote{mixedJob: jobstypes.VerdictVote_VERDICT_VOTE_VALID})
	var free, staked int
	var freeWeight, allWeight uint64
	entry := tab.number(t, "jobs.params.stake.zero_stake_draw_weight_udndr")
	for _, mid := range juries[mixedJob] {
		if isNew[mid] {
			free++
			freeWeight += entry
			allWeight += entry
		} else {
			staked++
			allWeight += stakes[mid]
		}
	}
	require.GreaterOrEqual(t, wcNewcomers-2, 15, "premise: at least fifteen free identities are candidates")
	require.Positive(t, staked, "the free identities do not take every seat")
	require.LessOrEqual(t, 2*freeWeight, allWeight, "nor a stake majority of them")
	for i, g := range c.nodes {
		require.Contains(t, c.job(g, mixedJob).State, "resolved+vindicated+quorum", "node %d", i)
	}

	// Day 45. The held part of an honest judge matured at day 15 and went to its wallet (held_pay_to_stake
	// false). The required stake is half of each minimum; the identity at 15 DNDR is drawn for work, and nobody
	// below 10 DNDR is.
	var honestJudge sanctionActor
	for _, mid := range slices.Sorted(maps.Keys(heldSeat)) {
		h := heldSeat[mid]
		if mid != judged && h > 0 && !c.welcomesRevoked()[mid] {
			honestJudge = byID[mid]
			break
		}
	}
	require.NotEmpty(t, honestJudge.id)
	// The keys are fresh at each run, so the draw differs: the judge may also hold the pay of another seat, from
	// another jury, and every held entry it has matures by day 45.
	walletBefore, heldBefore := c.balance(a, honestJudge), c.heldOf(honestJudge.id)
	require.GreaterOrEqual(t, heldBefore, heldSeat[honestJudge.id], "the seat's held pay is among the judge's held entries")
	c.jump(45, 0)
	require.Zero(t, c.heldOf(honestJudge.id), "the held seat pay matured")
	require.Equal(t, walletBefore.AddRaw(int64(heldBefore)), c.balance(a, honestJudge), "to the judge's wallet")
	for role, want := range map[jobstypes.StakeRole]uint64{
		jobstypes.StakeRole_STAKE_ROLE_MINER: 10_000_000, jobstypes.StakeRole_STAKE_ROLE_JUDGE: 5_000_000, jobstypes.StakeRole_STAKE_ROLE_BOTH: 10_000_000,
	} {
		q := c.required(role)
		require.Equal(t, want, q.RequiredStakeUdndr, "%s at day 45", role)
		require.True(t, q.OpenPhaseActive)
	}
	drawn := c.draws("d45")
	require.Positive(t, drawn[at15.id], "day 45: 15 DNDR covers the required 10 DNDR")
	for mid := range drawn {
		require.GreaterOrEqual(t, stakes[mid], uint64(10_000_000), "day 45: %s drawn below the required stake", mid)
	}

	// Day 59: the required stake is 19 333 333 udndr; 15 DNDR no longer works.
	c.jump(59, 0)
	require.Equal(t, uint64(19_333_333), c.required(jobstypes.StakeRole_STAKE_ROLE_MINER).RequiredStakeUdndr)
	drawn = c.draws("d59")
	require.Zero(t, drawn[at15.id], "day 59: 15 DNDR is below the required stake")
	require.Zero(t, drawn[judgeAlone.id])

	// Day 61, after the welcome. The judge alone at 10 DNDR is never drawn for work and still sits on juries;
	// a miner convicted under 20 DNDR works again only once its stake is complete.
	c.jump(61, 0)
	q := c.required(jobstypes.StakeRole_STAKE_ROLE_JUDGE)
	require.Equal(t, uint64(10_000_000), q.RequiredStakeUdndr)
	require.False(t, q.OpenPhaseActive)
	drawn = c.draws("d61")
	require.Zero(t, drawn[judgeAlone.id], "a judge alone is never drawn for work")
	require.Zero(t, drawn[at15.id])
	var convictJob, convicted string
	for id, m := range c.open("d61c", 1) {
		convictJob, convicted, primary = id, m[0], map[string]string{id: m[0]}
	}
	require.Equal(t, c.p.MinStake, c.stakeOf(convicted), "premise: only miners at 20 DNDR work after the welcome")
	juries = c.audit(primary, map[string]jobstypes.VerdictVote{convictJob: jobstypes.VerdictVote_VERDICT_VOTE_INVALID})
	require.Contains(t, juries[convictJob], judgeAlone.id, "the judge alone sits on juries")
	for _, mid := range juries[convictJob] {
		require.False(t, isNew[mid], "after the welcome a judge without stake is not drawn")
	}
	for i, g := range c.nodes {
		require.Contains(t, c.job(g, convictJob).State, "resolved+clawed+quorum", "node %d", i)
	}
	fallen := c.stakeOf(convicted)
	require.Less(t, fallen, c.p.MinStake, "the conviction takes the miner under 20 DNDR")
	drawn = c.draws("d61f")
	require.Zero(t, drawn[convicted], "a miner under its minimum does not work")
	m := byID[convicted]
	c.block(t, a, b, sanctionMessage{m, &jobstypes.MsgAddStake{Creator: m.address, MinerId: convicted, Amount: c.p.MinStake - fallen}})
	require.Equal(t, c.p.MinStake, c.stakeOf(convicted))
	drawn = c.draws("d61r")
	require.Positive(t, drawn[convicted], "its stake complete, it works again")
	t.Logf("welcome chain: %d blocks compared, day 61 reached at height %d", a.app.LastBlockHeight(), a.app.LastBlockHeight())
}

// draws opens wcJobsPerRun jobs and counts, per miner, the committees it sits on.
func (c *wcChain) draws(prefix string) map[string]int {
	c.t.Helper()
	out := map[string]int{}
	for _, members := range c.open(prefix, wcJobsPerRun) {
		for _, mid := range members {
			out[mid]++
		}
	}
	return out
}
