package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Conservation of a job's fee on every terminal path of a job opened by MsgOpenJob (R114, G9).
//
// For each path the client's fee must end, to the udndr, in exactly these places: the miners' wallets,
// the validators (fee_collector, swept into x/distribution), the team (team_address, or the Pools.Team
// counter), the treasury (the Pools.Treasury counter, coins kept by the jobs module), the judges (the
// emission module, counted in JudgeFees), the burn, and the client's own wallet. Every figure is read
// from the bank (every account's balance and the supply) or from the counter that names the owner of
// coins the jobs module keeps. Nothing is read from an event or from the handler's own bookkeeping.
//
// Money that is not the fee is accounted apart, named in each row (fcApart), and every leg of it is
// asserted on its own against the value the path implies:
//   - each miner's bond, miner by miner: a slash, a restitution (fcApart.stake);
//   - the disputer's wallet: the bond confiscated, returned, or returned with a reward (fcApart.disputer);
//   - the client refunded out of a convicted miner's slash rather than out of the fee (fcApart.fromBond);
//   - the treasury's share of those legs, derived from them (fcApart.treasury), so that a coin of the fee
//     sent to a bond or a wallet shows twice: on the leg it reached and on the destination it left;
//   - the G90 due of an unwound honest primary (judge_pay.go::unwoundHonestDue), paid by the emission
//     epoch out of the Reserve, never out of the fee: it is checked as a counter and kept out of the sum.
//
// Each path runs on two fresh chains fed the same signed blocks (sanction_replay_test.go::sanctionBlock),
// so every row also replays its money movements on a second node and compares the app hashes.
//
// Every path also runs with the open phase armed at the mainnet values (fcOpenPhase, G120): a miner below
// min_stake receives half of each pay in its wallet and the other half as held pay, an entry of the unbonding
// queue (keeper/held_pay.go::payMinerShare). The miner leg is then the wallet plus the held pay the job's pay
// queued, each derived from the row's params and not read from the keeper. Held pay a cheating sanction
// forfeits to the treasury, and the restitution that gives it back to the stake, are money apart from the
// fee, like the slashes (fcApart.held).

// fcEncPubkey is a well-formed 32-byte key in hex, the form msg_server_miner.go::CreateMiner accepts.
var fcEncPubkey = strings.Repeat("ab", 32)

// fcTeam names a team address, so that the team share leaves the module through the bank and is measured
// on a balance.
var fcTeam = sdk.AccAddress([]byte("fc-team-address-0001"))

// fcStake is each miner's bond. It clears the Nash guard of msg_server_open_job.go::OpenJob at the lowest
// audit rate the rows use (500 bps), and it is large enough that a slash covers a whole fee.
const fcStake = 2_000_000

// fcSplit is where one job's fee goes, destination by destination.
type fcSplit struct {
	miner, validators, team, treasury, judges, burned, refunded int64
	// perWinner is what each paid miner receives; every other miner receives nothing.
	perWinner int64
}

func (s fcSplit) sum() int64 {
	return s.miner + s.validators + s.team + s.treasury + s.judges + s.burned + s.refunded
}

func (s fcSplit) String() string {
	return fmt.Sprintf("miner=%d validators=%d team=%d treasury=%d judges=%d burned=%d refunded=%d sum=%d",
		s.miner, s.validators, s.team, s.treasury, s.judges, s.burned, s.refunded, s.sum())
}

// fcRedundant is the k=3 split of msg_server_payout.go::Payout, the raw settlement of verification_mode 0 (G154
// retired the one by cosine): the burn at fee_burn_bps, the rest shared equally by the winners, the rounding surplus
// back to the client.
func fcRedundant(winners uint64) func(jobstypes.Params, uint64) fcSplit {
	return func(p jobstypes.Params, fee uint64) fcSplit {
		burn := fee * p.FeeBurnBps / 10000
		per := (fee - burn) / winners
		return fcSplit{miner: int64(per * winners), burned: int64(burn), refunded: int64(fee - burn - per*winners), perWinner: int64(per)}
	}
}

// fcFinal is the optimistic split of msg_server_settle_semantic.go::settleOptimistic, retained whole at
// hold_bps = 10000 and paid at finality by antievasion.go::releaseHeld and protocol_cut.go::payRetainedCut.
func fcFinal(p jobstypes.Params, fee uint64) fcSplit {
	burn := fee * p.FeeBurnBps / 10000
	cut := fee * p.ProtocolFeeBps / 10000
	judges := fee * p.JudgeShareBps / 10000
	validators := cut * p.ValidatorRewardBps / 10000
	team := cut * p.TeamFeeBps / 10000
	miner := fee - burn - cut - judges
	return fcSplit{miner: int64(miner), validators: int64(validators), team: int64(team),
		treasury: int64(cut - validators - team), judges: int64(judges), burned: int64(burn), perWinner: int64(miner)}
}

// fcRefund is the whole fee back to the client: job_expiry.go::expireUnservedJob, and
// antievasion.go::refundRetainedToClient on a job whose whole fee is still retained.
func fcRefund(_ jobstypes.Params, fee uint64) fcSplit { return fcSplit{refunded: int64(fee)} }

// fcApart is the money of a row that is not the fee, leg by leg.
type fcApart struct {
	// stake is each miner's change of bond (its stake plus its entries in the unbonding queue that are not
	// held pay), by miner id. A miner the map does not name keeps its bond to the unit.
	stake map[string]int64
	// held is each miner's change of held pay that is not the fee, by miner id: minus what a cheating sanction
	// took to the treasury (held_pay.go::forfeitHeldPay, every held entry of the miner). The held pay a pay of
	// this job queues is the fee's, on the miner leg. A restitution gives the forfeited pay back to the stake
	// (slash_miner.go::restitutionOwed), so it shows on stake, not here.
	held map[string]int64
	// disputer is the change of the disputer's wallet: -bond when the bond is confiscated, 0 when it is
	// returned, +reward when the dispute is upheld (the bond and the reward come back together).
	disputer int64
	// fromBond is what the client receives out of a convicted miner's slash, not out of the fee.
	fromBond int64
}

// treasury is the treasury's intake that is not the fee: what the bonds, the held pay and the disputer's
// wallet lost, net of what the client received from a slash. slash_miner.go::slashMiner credits the slash
// less the client's part and the forfeited held pay, a restitution (ResolveDispute, AdjudicateDispute)
// debits what it gives back, a confiscated bond is credited and a reward debited.
func (a fcApart) treasury() int64 {
	n := -a.disputer - a.fromBond
	for _, d := range a.stake {
		n -= d
	}
	for _, d := range a.held {
		n -= d
	}
	return n
}

// fcLedger is everything a fee can reach, read at one height.
type fcLedger struct {
	bal                                             map[string]int64 // every account holding udndr
	supply                                          int64
	treasury, teamPool, validatorsPool, minerLocked int64            // the jobs module's Pools counters
	stake                                           map[string]int64 // each miner's stake plus its unbonding entries that are not held pay, by miner id
	held                                            map[string]int64 // each miner's held pay of the open phase (its held entries), by miner id
	heldEntries                                     []jobstypes.UnbondingEntry
	now                                             int64 // the time of the block read
	security, judgeFees, dues                       int64 // emission counters, and the G90 dues not yet paid
	surplus                                         int64 // jobs module balance minus every liability it carries
}

// fcNow is the time of the chain's last block: sanction_replay_test.go::sanctionBlock gives block h the time
// guardStart + (h - 1) seconds, and startGuardChain gives block 1 guardStart.
func fcNow(c *guardChain) int64 { return guardStart.Unix() + c.app.LastBlockHeight() - 1 }

func fcItem(t *testing.T, ctx sdk.Context, item collections.Item[uint64]) int64 {
	t.Helper()
	v, err := item.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0
	}
	require.NoError(t, err)
	return int64(v)
}

func fcSnapshot(t *testing.T, c *guardChain) fcLedger {
	t.Helper()
	ctx := c.headCtx()
	l := fcLedger{bal: map[string]int64{}, stake: map[string]int64{}, held: map[string]int64{}, now: fcNow(c)}
	c.app.BankKeeper.IterateAllBalances(ctx, func(addr sdk.AccAddress, coin sdk.Coin) bool {
		if coin.Denom == "udndr" {
			l.bal[addr.String()] = coin.Amount.Int64()
		}
		return false
	})
	l.supply = c.app.BankKeeper.GetSupply(ctx, "udndr").Amount.Int64()
	k := c.app.JobsKeeper
	pools, err := k.Pools.Get(ctx)
	if !errors.Is(err, collections.ErrNotFound) {
		require.NoError(t, err)
	}
	l.treasury, l.teamPool = int64(pools.Treasury), int64(pools.Team)
	l.validatorsPool, l.minerLocked = int64(pools.Validators), int64(pools.MinerLocked)
	require.NoError(t, k.Miner.Walk(ctx, nil, func(id string, m jobstypes.Miner) (bool, error) {
		l.stake[id] += int64(m.Stake)
		return false, nil
	}))
	require.NoError(t, k.UnbondingQueue.Walk(ctx, nil, func(_ uint64, e jobstypes.UnbondingEntry) (bool, error) {
		if e.Held {
			l.held[e.MinerId] += int64(e.Amount)
			l.heldEntries = append(l.heldEntries, e)
		} else {
			l.stake[e.MinerId] += int64(e.Amount)
		}
		return false, nil
	}))
	require.NoError(t, k.UnwoundHonestDue.Walk(ctx, nil, func(_ string, n uint64) (bool, error) {
		l.dues += int64(n)
		return false, nil
	}))
	l.security = fcItem(t, ctx, c.app.EmissionKeeper.SecurityDistributedTotal)
	l.judgeFees = fcItem(t, ctx, c.app.EmissionKeeper.JudgeFees)
	// jobs_accounting_test.go::jobsSurplus counts every liability of the module, the judges' retained share
	// included (jobs_surplus_judge_share_test.go::TestAppJobsSurplusCountsTheJudgesShare).
	surplus, err := jobsSurplus(ctx, k, math.NewInt(l.bal[authtypes.NewModuleAddress(jobstypes.ModuleName).String()]))
	require.NoError(t, err, "the jobs module backs every liability it carries")
	l.surplus = surplus.Int64()
	return l
}

// fcRun drives one job on two chains.
type fcRun struct {
	t         *testing.T
	a, b      *guardChain
	byID      map[string]sanctionActor
	miners    []sanctionActor
	client    sanctionActor
	disputer  sanctionActor // zero when the path has no human dispute
	primary   string        // the optimistic primary, once known
	committee []string      // the k=3 committee, in the order its members committed the row's results
	p         jobstypes.Params
	id        string
	fee       uint64
	retry     bool // the lottery drew a job this path needs undrawn: rerun under another id
	// heldBefore is each miner's held pay when the row's job opens, by miner id: what the warm-up left
	// (fcRun.warmUp), none with the open phase off.
	heldBefore map[string]int64
}

// heldShare is the part of a pay the open phase holds back, derived from the row's params and not read
// from the keeper: open_phase.held_pay_bps of the pay, rounded down, for a miner below min_stake while the
// phase is on, which every miner of the bench is (fcStart and fcCheck hold the premise). 0 with the phase off.
func (r *fcRun) heldShare(pay int64) int64 {
	o := r.p.OpenPhase
	if o == nil || !o.Enabled {
		return 0
	}
	return pay * int64(o.HeldPayBps) / 10000 // pay <= a fee of the bench, bps <= 10000: no overflow
}

// forfeit is what a cheating sanction takes from a miner's held pay: all of it (held_pay.go::forfeitHeldPay),
// the held pay the miner held when the job opened and the share of `paid`, what this job paid it before the
// conviction.
func (r *fcRun) forfeit(mid string, paid int64) int64 { return r.heldBefore[mid] + r.heldShare(paid) }

func (r *fcRun) block(msgs ...sanctionMessage) {
	r.t.Helper()
	sanctionBlock(r.t, r.a, r.b, msgs...)
}

func (r *fcRun) clientSends(msg sdk.Msg) sanctionMessage { return sanctionMessage{r.client, msg} }

func (r *fcRun) job() jobstypes.Job {
	r.t.Helper()
	j, err := r.a.app.JobsKeeper.Job.Get(r.a.headCtx(), r.id)
	require.NoError(r.t, err)
	return j
}

func (r *fcRun) members() []string {
	r.t.Helper()
	return r.membersOf(r.id)
}

func (r *fcRun) membersOf(id string) []string {
	r.t.Helper()
	q, err := jobskeeper.NewQueryServerImpl(r.a.app.JobsKeeper).AssignedCommittee(r.a.headCtx(), &jobstypes.QueryAssignedCommitteeRequest{JobId: id})
	require.NoError(r.t, err)
	return q.Members
}

// warmUp pays k=3 jobs, unanimous, until every miner holds held pay, before the row's job opens: a
// cheating sanction on the row then forfeits held pay that is not the row's fee (held_pay.go::forfeitHeldPay
// takes every held entry of the miner), and a restitution gives it back with the slash
// (slash_miner.go::restitutionOwed). It runs in the redundant mode, whatever the row's, under the params w.
// Each miner's held pay is then held to the share of its warm-up pays, derived from w, and each held entry to
// the miner's payee, its operator (no payout address is set): a defect of the warm-up's own pays cannot hide
// in heldBefore.
func (r *fcRun) warmUp(w jobstypes.Params) {
	r.t.Helper()
	pay := fcRedundant(3)(w, 1000).perWinner
	share := pay * int64(w.OpenPhase.HeldPayBps) / 10000
	want := map[string]int64{}
	for round := 0; ; round++ {
		l := fcSnapshot(r.t, r.a)
		require.Equal(r.t, want, l.held, "each miner holds the share of its warm-up pays, %d of each pay of %d", share, pay)
		for _, e := range l.heldEntries {
			require.Equal(r.t, r.byID[e.MinerId].address, e.Recipient, "held entry %d is owed to the payee of miner %s", e.Seq, e.MinerId)
		}
		missing := 0
		for _, m := range r.miners {
			if l.held[m.id] == 0 {
				missing++
			}
		}
		if missing == 0 {
			return
		}
		require.Less(r.t, round, 4, "premise: %d miners still hold no held pay after %d warm-up rounds", missing, round)
		var opens, commits, payouts []sanctionMessage
		ids := make([]string, len(r.miners))
		for i := range ids {
			ids[i] = fmt.Sprintf("%sw%d-%d", r.id, round, i)
			opens = append(opens, r.clientSends(&jobstypes.MsgOpenJob{Creator: r.client.address, JobId: ids[i], Fee: 1000}))
			payouts = append(payouts, r.clientSends(&jobstypes.MsgPayout{Creator: r.client.address, JobId: ids[i]}))
		}
		r.block(opens...)
		r.block() // the committee seed is revealed one block after the open
		for _, id := range ids {
			for _, mid := range r.membersOf(id) {
				commits = append(commits, r.commit(id, mid, "1,2,3"))
				want[mid] += share
			}
		}
		r.block(commits...)
		r.block(payouts...)
	}
}

func (r *fcRun) commit(key, mid, result string) sanctionMessage {
	miner := r.byID[mid]
	return sanctionMessage{miner, &jobstypes.MsgCreateCommit{Creator: miner.address, JobId: key + "__" + mid, ResultCommit: appResultFor(key+"__"+mid, result), AnswerHash: appAnswerHashFor(key + "__" + mid)}}
}

func (r *fcRun) jury(key string) []string {
	r.t.Helper()
	seats, err := r.a.app.JobsKeeper.AuditCommittee.Get(r.a.headCtx(), key)
	require.NoError(r.t, err)
	return strings.Split(seats, ",")
}

// vote has every seat of the jury anchored under `juryKey` post `result` under `commitKey`.
func (r *fcRun) vote(juryKey, commitKey, result string) {
	r.t.Helper()
	var msgs []sanctionMessage
	for _, mid := range r.jury(juryKey) {
		msgs = append(msgs, r.commit(commitKey, mid, result))
	}
	r.block(msgs...)
}

func (r *fcRun) until(marker string, limit int) {
	r.t.Helper()
	for i := 0; !strings.Contains(r.job().State, marker); i++ {
		require.Less(r.t, i, limit, "job %s never reached %q (state %q)", r.id, marker, r.job().State)
		r.block()
	}
}

// pickDisputer takes the first miner outside the job's committee, so that its wallet moves only by the bond.
func (r *fcRun) pickDisputer() {
	r.t.Helper()
	in := map[string]bool{}
	for _, mid := range r.members() {
		in[mid] = true
	}
	for _, m := range r.miners {
		if !in[m.id] {
			r.disputer = m
			return
		}
	}
	r.t.Fatal("no miner outside the committee to dispute")
}

func (r *fcRun) dispute() {
	r.block(sanctionMessage{r.disputer, &jobstypes.MsgDisputeVerdict{Creator: r.disputer.address, JobId: r.id}})
}

func (r *fcRun) adjudicate() {
	r.block(r.clientSends(&jobstypes.MsgAdjudicateDispute{Creator: r.client.address, JobId: r.id}))
}

// settle runs the optimistic settlement: the seed block, the primary's commit, then
// msg_server_settle_semantic.go::settleOptimistic. The lottery is due at the next block.
func (r *fcRun) settle() {
	r.t.Helper()
	r.block()
	r.primary = r.members()[0]
	r.block(r.commit(r.id, r.primary, "1,2,3"))
	r.block(r.clientSends(&jobstypes.MsgSettleSemantic{Creator: r.client.address, JobId: r.id}))
	_, err := r.a.app.JobsKeeper.HeldFee.Get(r.a.headCtx(), r.id)
	require.NoError(r.t, err, "premise: the whole fee is retained at hold_bps = 10000")
}

// lotteryReleased runs the lottery block and reports whether the job was left undrawn and released. A
// drawn job sends the row to another id: the draw is a function of the height's seed and the job id. A
// drawn job keeps its retention, whether its jury was anchored (`+disputed`) or deferred below the jury
// floor (audit_sampling.go::runOptimisticAudit, AuditSelected, no state mark): both count as drawn.
func (r *fcRun) lotteryReleased() bool {
	r.t.Helper()
	r.block()
	held, err := r.a.app.JobsKeeper.HeldFee.Has(r.a.headCtx(), r.id)
	require.NoError(r.t, err)
	if held || strings.Contains(r.job().State, "disputed") {
		r.retry = true
		return false
	}
	return true
}

// anchored reports which juries are anchored on the job: the audit jury the lottery draws (`<id>`), the
// re-adjudication jury a dispute draws (`<id>__redo`), and the mark of a human dispute
// (redo_committee.go::humanDisputeKey). They choose the branch of audit_sampling.go::resolveDisputedAudit.
func (r *fcRun) anchored() (audit, redo, human bool) {
	r.t.Helper()
	k, ctx := r.a.app.JobsKeeper, r.a.headCtx()
	var err error
	audit, err = k.AuditCommittee.Has(ctx, r.id)
	require.NoError(r.t, err)
	redo, err = k.AuditCommittee.Has(ctx, r.id+"__redo")
	require.NoError(r.t, err)
	human, err = k.AuditCommittee.Has(ctx, r.id+"__humandispute")
	require.NoError(r.t, err)
	return audit, redo, human
}

// requireExitsRefused holds the premise that keeps the `continue` of msg_server_payout.go::Payout on a
// winner whose record is gone out of reach: a member that answered cannot leave while its job is live
// (miner_vitality.go::hasOpenObligation, clause (d), read by DeleteMiner and by the prune). Each exit is
// tried on a throwaway branch of the state.
func (r *fcRun) requireExitsRefused() {
	r.t.Helper()
	srv := jobskeeper.NewMsgServerImpl(r.a.app.JobsKeeper)
	require.NotEmpty(r.t, r.committee)
	for _, mid := range r.committee {
		branch, _ := r.a.headCtx().CacheContext()
		_, err := srv.DeleteMiner(branch, &jobstypes.MsgDeleteMiner{Creator: r.byID[mid].address, MinerId: mid})
		require.ErrorContains(r.t, err, "exit refused: open obligations",
			"premise: member %s answered, so it cannot leave before the payout", mid)
	}
}

// requireRefused tries one message on a throwaway branch of the state, as requireExitsRefused does, and holds its
// refusal to the reason the handler gives. Nothing of the branch is written: a refused message moves no coin, and
// the row's measure covers whatever path the job takes after it.
func (r *fcRun) requireRefused(reason string, try func(jobstypes.MsgServer, sdk.Context) error) {
	r.t.Helper()
	branch, _ := r.a.headCtx().CacheContext()
	require.ErrorContains(r.t, try(jobskeeper.NewMsgServerImpl(r.a.app.JobsKeeper), branch), reason)
}

// resolve runs the authority's MsgResolveDispute on both chains, at the time of the head block: a message of
// the authority runs inside a block, and headCtx carries no time, which would date the held pay that a release
// queues (held_pay.go::queueHeldPay) at year 1, already due.
func (r *fcRun) resolve(upheld bool) {
	r.t.Helper()
	for _, c := range []*guardChain{r.a, r.b} {
		authority := sdk.AccAddress(c.app.JobsKeeper.GetAuthority()).String()
		_, err := jobskeeper.NewMsgServerImpl(c.app.JobsKeeper).ResolveDispute(c.headCtx().WithBlockTime(time.Unix(fcNow(c), 0).UTC()),
			&jobstypes.MsgResolveDispute{Authority: authority, JobId: r.id, Upheld: upheld})
		require.NoError(r.t, err)
	}
	r.block()
}

func fcSalt(i int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("fc-salt-%d", i)))
	return hex.EncodeToString(sum[:])
}

// fcRow is one terminal path.
type fcRow struct {
	name   string
	id     string
	mode1  bool
	fee    uint64
	tune   func(*jobstypes.Params)
	drive  func(*fcRun)
	marker string
	want   func(jobstypes.Params, uint64) fcSplit
	apart  func(*fcRun) fcApart                  // the money that is not the fee; nil: no bond and no wallet but the fee's moves
	g90    func(jobstypes.Params, uint64) uint64 // the G90 due recorded for the primary, paid from the Reserve
	// undeclared leaves every miner out of the judges' pool (no MsgDeclareJudge), so no jury can be drawn.
	undeclared bool
}

func fcParams(mode1 bool) jobstypes.Params {
	// The redundant set the bench was written on (redundant_params_fixture_test.go::appRedundant): since G160 the
	// default is optimistic and Validate refuses mode 0, so the set is written with Params.Set.
	p := appRedundantParams()
	p.CommitteeRevealDelay = 1
	p.CommitteeSeedSource = 1
	p.DisputeWindow = 2
	p.AuditResolveTimeout = 5
	p.DisputeBond = 1000
	p.JobExpiryBlocks = 100
	p.TeamAddress = fcTeam.String()
	if mode1 {
		p.VerificationMode = 1
		p.HoldBps = 10000
		p.AuditSampleBps = 10000
		p.JudgeShareBps = 800
		p.JudgePayMode = jobstypes.JudgePayMode_JUDGE_PAY_MODE_PRESENCE
	}
	return p
}

// fcOpenPhase arms the open phase at the values of the mainnet table
// (dendra/onchain-staging/mainnet-genesis-table.json, R189): entry_stake_udndr 0, held_pay_bps 5000,
// held_pay_seconds 1 209 600, held_pay_to_stake true, min_stake and presence_floor_stake_udndr 30 DNDR, the
// ramp and the end of the phase 30 days after the start. Every miner of the bench holds fcStake, below
// min_stake, so the phase welcomes it (keeper/stake.go::openPhaseWelcomes) and holds half of each of its pays.
// Two mainnet values stay off: open_phase.jury_min_stake_udndr (30 DNDR), since the jurors of the bench are its
// miners and none holds 30 DNDR, and the newcomer rules of the stake group (newcomer_audit_bps 10000), which
// would audit every optimistic job and leave no row undrawn.
func fcOpenPhase(p *jobstypes.Params) {
	end := guardStart.Unix() + 30*24*3600
	p.MinStake = 30_000_000
	p.OpenPhase = &jobstypes.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0, RampStartTime: end, RampEndTime: end,
		EndTime: end, HeldPayBps: 5000, HeldPaySeconds: 1_209_600, HeldPayToStake: true, PresenceFloorStakeUdndr: 30_000_000}
}

func fcRows() []fcRow {
	k3Commits := func(results ...string) func(*fcRun) []sanctionMessage {
		return func(r *fcRun) []sanctionMessage {
			r.block() // the committee seed is revealed one block after the open
			members := r.members()
			require.Len(r.t, members, len(results))
			r.committee = members
			var msgs []sanctionMessage
			for i, mid := range members {
				msgs = append(msgs, r.commit(r.id, mid, results[i]))
			}
			return msgs
		}
	}
	payout := func(r *fcRun) sanctionMessage {
		return r.clientSends(&jobstypes.MsgPayout{Creator: r.client.address, JobId: r.id})
	}
	sampleAt500 := func(p *jobstypes.Params) { p.AuditSampleBps = 500 }
	// slash_miner.go::slashMiner: (stake + liable unbonding) x bps / 10000, at SlashLeakBps on every path
	// below; no miner has queued anything, so the base is fcStake.
	slash := func(r *fcRun) int64 { return int64(fcStake * r.p.SlashLeakBps / 10000) }
	bond := func(r *fcRun) int64 { return int64(r.p.DisputeBond) }
	// The k=3 rows give the third member the dissenting result: it is the one slashed, and the conviction
	// forfeits its held pay, none of which this job paid it.
	outlierSlashed := func(r *fcRun) fcApart {
		o := r.committee[2]
		return fcApart{stake: map[string]int64{o: -slash(r)}, held: map[string]int64{o: -r.forfeit(o, 0)}}
	}
	// An upheld dispute gives the outlier back its slash and the held pay the conviction forfeited, both to
	// its stake (slash_miner.go::restitutionOwed): the slash nets out, the held pay moves to the stake.
	outlierRestored := func(r *fcRun) fcApart {
		o := r.committee[2]
		f := r.forfeit(o, 0)
		return fcApart{stake: map[string]int64{o: f}, held: map[string]int64{o: -f}}
	}
	// The primary of an optimistic row convicted while the whole fee is retained: this job paid it nothing.
	primarySlashed := func(r *fcRun) fcApart {
		return fcApart{stake: map[string]int64{r.primary: -slash(r)}, held: map[string]int64{r.primary: -r.forfeit(r.primary, 0)}}
	}
	bondConfiscated := func(r *fcRun) fcApart { return fcApart{disputer: -bond(r)} }
	// k3Settled is the redundant settlement that still runs since G154: msg_server_finalize_job.go::FinalizeJob
	// slashes the outlier, a cheating sanction with its slash record, then msg_server_payout.go::Payout pays the two
	// members of the majority. Both compare the commits as strings. The bench's commits carry the embedding hash of
	// their text under fixed parts (answer_hash_fixture_test.go::appEmbeddingHashOf), so two members that post one
	// text anchor one string: a majority honest miners never form, since each hash names its miner, but that any two
	// members anchoring the same string still reach.
	k3Settled := func(r *fcRun) {
		r.block(k3Commits("1,0", "1,0", "0,1")(r)...)
		r.pickDisputer()
		r.block(r.clientSends(&jobstypes.MsgFinalizeJob{Creator: r.client.address, JobId: r.id}))
		r.block(payout(r))
	}
	return []fcRow{
		{
			name: "k3/Payout_unanimous", id: "fcpay", fee: 10000, marker: "+paid", want: fcRedundant(3),
			drive: func(r *fcRun) {
				r.block(k3Commits("1,2,3", "1,2,3", "1,2,3")(r)...)
				r.requireExitsRefused()
				r.block(payout(r))
			},
		},
		{
			// G154 retired the redundant settlement by cosine: msg_server_settle_semantic.go::SettleSemantic refuses
			// in verification_mode 0, so the committee's commits settle nothing there. Nobody else settles the job,
			// and at its expiry the escrow returns to the client in full (job_expiry.go::canStillSettle answers false
			// in mode 0); nobody is paid and no bond moves.
			name: "k3/SettleSemantic_refused_expireUnservedJob_refund", id: "fcsem", fee: 10007,
			marker: "+expired+refunded", want: fcRefund,
			drive: func(r *fcRun) {
				r.block(k3Commits("1,0", "1,0", "0,1")(r)...)
				r.requireRefused("the redundant semantic settlement is retired", func(s jobstypes.MsgServer, ctx sdk.Context) error {
					_, err := s.SettleSemantic(ctx, &jobstypes.MsgSettleSemantic{Creator: r.client.address, JobId: r.id})
					return err
				})
				r.until("+expired+refunded", 110)
			},
		},
		{
			name: "k3/FinalizeJob_then_Payout", id: "fcfin", fee: 10007, marker: "+finalized+paid", want: fcRedundant(2),
			apart: outlierSlashed,
			drive: func(r *fcRun) {
				r.block(k3Commits("1,2,3", "1,2,3", "3,2,1")(r)...)
				r.block(r.clientSends(&jobstypes.MsgFinalizeJob{Creator: r.client.address, JobId: r.id}))
				r.requireExitsRefused()
				r.block(payout(r))
			},
		},
		{
			// msg_server_verify_semantic.go::VerifySemantic is retired (G154) and refuses: it slashes nobody. Then
			// msg_server_payout.go::Payout, which refuses only a paid job (job_state.go::jobIsPaid), pays the two
			// members of the majority, and the outlier keeps its bond.
			name: "k3/VerifySemantic_refused_then_Payout", id: "fcver", fee: 10007, marker: "+paid", want: fcRedundant(2),
			drive: func(r *fcRun) {
				r.block(k3Commits("1,0", "1,0", "0,1")(r)...)
				r.requireRefused("verify-semantic is retired", func(s jobstypes.MsgServer, ctx sdk.Context) error {
					_, err := s.VerifySemantic(ctx, &jobstypes.MsgVerifySemantic{Creator: r.client.address, JobId: r.id})
					return err
				})
				r.requireExitsRefused()
				r.block(payout(r))
			},
		},
		{
			// Upheld by the authority: restitution of the recorded slash and of the forfeited held pay, then
			// a reward of min(bond, treasury left) = 0. No leg moves but the held pay, back to the stake.
			// msg_server_dispute.go::ResolveDispute is the one restitution left: G154 took it out of
			// AdjudicateDispute, which judges an optimistic primary only.
			name: "k3/FinalizeJob_Payout_then_ResolveDispute_upheld_restitution", id: "fcrku", fee: 10007,
			marker: "+resolved", want: fcRedundant(2), apart: outlierRestored,
			drive: func(r *fcRun) {
				k3Settled(r)
				r.dispute()
				r.resolve(true)
			},
		},
		{
			name: "k3/FinalizeJob_Payout_then_ResolveDispute_rejected", id: "fcrkr", fee: 10007,
			marker: "+resolved", want: fcRedundant(2),
			apart: func(r *fcRun) fcApart { a := outlierSlashed(r); a.disputer = -bond(r); return a },
			drive: func(r *fcRun) {
				k3Settled(r)
				r.dispute()
				r.resolve(false)
			},
		},
		{
			// Nobody adjudicates, and no jury may: once the dispute window has elapsed,
			// msg_server_adjudicate.go::AdjudicateDispute still refuses a job of the redundant settlement (G154). At
			// the deadline a non-optimistic job is resolved with the bond returned
			// (audit_sampling.go::resolveDisputedAudit, "innocence by default"), and the slash stands.
			name: "k3/FinalizeJob_Payout_then_dispute_timeout_bond_returned", id: "fctko", fee: 10007,
			marker: "+resolved", want: fcRedundant(2), apart: outlierSlashed,
			drive: func(r *fcRun) {
				k3Settled(r)
				r.dispute()
				for i := uint64(0); i < r.p.DisputeWindow; i++ {
					r.block()
				}
				r.requireRefused("judges an optimistic primary only", func(s jobstypes.MsgServer, ctx sdk.Context) error {
					_, err := s.AdjudicateDispute(ctx, &jobstypes.MsgAdjudicateDispute{Creator: r.client.address, JobId: r.id})
					return err
				})
				r.until("+resolved", 10)
				require.NotContains(r.t, r.job().State, "adjudicated", "premise: the deadline resolved the dispute, not an adjudication")
			},
		},
		{
			name: "optimistic/lottery_not_drawn_releaseHeld", id: "fcrel", mode1: true, fee: 10007, tune: sampleAt500,
			marker: "+paid+optimistic", want: fcFinal,
			drive: func(r *fcRun) {
				r.settle()
				r.lotteryReleased()
			},
		},
		{
			name: "optimistic/audit_timeout_vindicated_releaseHeld", id: "fcvin", mode1: true, fee: 10007,
			marker: "+resolved+vindicated+quorum", want: fcFinal,
			drive: func(r *fcRun) {
				r.settle()
				r.block()
				r.vote(r.id, r.id+"__verdict", "1")
				r.until("+resolved", 10)
			},
		},
		{
			name: "optimistic/audit_timeout_clawed_slashCheatedPrimary", id: "fccla", mode1: true, fee: 10007,
			// antievasion.go::slashCheatedPrimary refunds the whole retention first, so the client is owed
			// nothing from the slash: the slash goes whole to the treasury.
			marker: "+resolved+clawed+quorum", want: fcRefund, apart: primarySlashed,
			drive: func(r *fcRun) {
				r.settle()
				r.block()
				r.vote(r.id, r.id+"__verdict", "0")
				r.until("+resolved", 10)
			},
		},
		{
			name: "optimistic/audit_timeout_silent_jury_unwindStrandedRetention", id: "fcunw", mode1: true, fee: 10007,
			tune:   func(p *jobstypes.Params) { p.AuditUnwindBlocks = p.AuditResolveTimeout },
			marker: "+resolved+unwound", want: fcRefund,
			drive: func(r *fcRun) {
				r.settle()
				r.block()
				r.until("+resolved", 12)
			},
		},
		{
			name: "optimistic/sealed_jury_closed_unwindClosedSealedJury_G90", id: "fcg90", mode1: true, fee: 10007,
			tune: func(p *jobstypes.Params) {
				p.SealedVerdicts = true
				p.VerdictCommitBlocks = 2
				p.VerdictRevealBlocks = 2
				p.AuditMaxRounds = 1
				p.UnwoundHonestPayBps = 5000
			},
			marker: "+resolved+unwound", want: fcRefund,
			// judge_pay.go::unwoundHonestDue: held * unwound_honest_pay_bps / 10000, held being the retained minerNet.
			g90: func(p jobstypes.Params, fee uint64) uint64 {
				return uint64(fcFinal(p, fee).miner) * p.UnwoundHonestPayBps / 10000
			},
			drive: func(r *fcRun) {
				r.settle()
				r.block() // the lottery draws; the sealed jury and its round are anchored
				round, err := r.a.app.JobsKeeper.VerdictRounds.Get(r.a.headCtx(), r.id)
				require.NoError(r.t, err)
				audit := jobstypes.JuryKind_JURY_KIND_AUDIT
				valid := jobstypes.VerdictVote_VERDICT_VOTE_VALID
				var seals, reveals []sanctionMessage
				// Four valid votes: at the slash floor (antievasion.go::effectiveSlashFloor), under the bar of
				// two thirds of fifteen seats, so the closed jury neither vindicates nor slashes.
				for i, mid := range r.jury(r.id)[:4] {
					juror := r.byID[mid]
					seals = append(seals, sanctionMessage{juror, &jobstypes.MsgSealVerdict{Creator: juror.address, JobId: r.id,
						MinerId: mid, Jury: audit, Round: 1, Seal: jobstypes.SealOf(guardChainID, r.id, mid, audit, 1, valid, fcSalt(i))}})
					reveals = append(reveals, sanctionMessage{juror, &jobstypes.MsgRevealVerdict{Creator: juror.address, JobId: r.id,
						MinerId: mid, Jury: audit, Round: 1, Vote: valid, Salt: fcSalt(i)}})
				}
				r.block(seals...)
				for r.a.app.LastBlockHeight() < round.CommitEnd {
					r.block()
				}
				r.block(reveals...)
				r.until("+resolved", 10)
			},
		},
		{
			// The slash runs while the whole fee is retained (owed 0, msg_server_adjudicate.go), and the
			// reward, min(bond, treasury), is the whole bond since the slash fed the treasury.
			name: "optimistic/human_dispute_AdjudicateDispute_cheat", id: "fcadc", mode1: true, fee: 10007,
			marker: "+resolved+adjudicated", want: fcRefund,
			apart: func(r *fcRun) fcApart { a := primarySlashed(r); a.disputer = bond(r); return a },
			drive: func(r *fcRun) {
				r.settle()
				r.pickDisputer()
				r.dispute() // the lottery of the same block draws the audit jury without the disputer
				r.vote(r.id, r.id+"__verdict", "0")
				r.adjudicate()
			},
		},
		{
			name: "optimistic/human_dispute_AdjudicateDispute_vindicated", id: "fcadv", mode1: true, fee: 10007,
			marker: "+resolved+adjudicated", want: fcFinal, apart: bondConfiscated,
			drive: func(r *fcRun) {
				r.settle()
				r.pickDisputer()
				r.dispute()
				r.vote(r.id, r.id+"__verdict", "1")
				r.adjudicate()
			},
		},
		{
			// No slash on this path, and the treasury is still empty (the whole cut is retained): the reward,
			// min(bond, treasury), is 0 and the bond simply comes back.
			name: "optimistic/human_dispute_ResolveDispute_upheld", id: "fcrdu", mode1: true, fee: 10007,
			marker: "+resolved", want: fcRefund,
			drive: func(r *fcRun) {
				r.settle()
				r.pickDisputer()
				r.dispute()
				r.resolve(true)
			},
		},
		{
			name: "optimistic/human_dispute_ResolveDispute_rejected", id: "fcrdr", mode1: true, fee: 10007,
			marker: "+resolved", want: fcFinal, apart: bondConfiscated,
			drive: func(r *fcRun) {
				r.settle()
				r.pickDisputer()
				r.dispute()
				r.resolve(false)
			},
		},
		{
			// Branch (i) of audit_sampling.go::resolveDisputedAudit: a redo jury anchored and silent, no
			// audit jury: the bond is returned. Nothing is retained any more (the lottery released it).
			name: "optimistic/released_then_dispute_redo_silent_bond_returned", id: "fcsil", mode1: true, fee: 10007,
			tune: sampleAt500, marker: "+resolved", want: fcFinal,
			drive: func(r *fcRun) {
				r.settle()
				if !r.lotteryReleased() {
					return
				}
				r.pickDisputer()
				r.dispute()
				audit, redo, human := r.anchored()
				require.True(r.t, !audit && redo && human, "premise: branch (i), a human dispute with a redo jury and no audit jury")
				r.until("+resolved", 10)
			},
		},
		{
			// Branch (ii) of audit_sampling.go::resolveDisputedAudit: no miner is a declared judge, so the
			// dispute draws no redo jury and the lottery left the job undrawn: nobody was summoned, the
			// dispute is unfounded and the bond goes to the treasury.
			name: "optimistic/released_then_dispute_no_committee_unfounded", id: "fcunf", mode1: true, fee: 10007,
			tune: sampleAt500, undeclared: true, marker: "+resolved", want: fcFinal, apart: bondConfiscated,
			drive: func(r *fcRun) {
				r.settle()
				if !r.lotteryReleased() {
					return
				}
				r.pickDisputer()
				r.dispute()
				audit, redo, human := r.anchored()
				require.True(r.t, !audit && !redo && human, "premise: branch (ii), a human dispute and no jury anchored")
				r.until("+resolved", 10)
			},
		},
		{
			// The redo jury votes the primary's answer invalid, each seat under `<id>__redo__verdict__<juror>`
			// (G154), and msg_server_adjudicate.go::AdjudicateDispute counts it as it counts the audit jury.
			// The job was released, so the slash owes the client the whole fee (slash_miner.go::slashMiner,
			// owed = fee - retainedTotal) up to the slash; the reward is the whole bond, the treasury holding
			// the rest of the slash. The conviction also forfeits the held pay, the share of this job's pay
			// included: it reached the miner leg, then left it for the treasury.
			name: "optimistic/released_then_dispute_convicted_client_refunded_from_bond", id: "fccon", mode1: true, fee: 10007,
			tune: sampleAt500, marker: "+resolved+adjudicated", want: fcFinal,
			apart: func(r *fcRun) fcApart {
				a := primarySlashed(r)
				a.held[r.primary] = -r.forfeit(r.primary, fcFinal(r.p, r.fee).miner)
				a.disputer = bond(r)
				a.fromBond = min(int64(r.fee), slash(r))
				return a
			},
			drive: func(r *fcRun) {
				r.settle()
				if !r.lotteryReleased() {
					return
				}
				r.pickDisputer()
				r.dispute()
				r.vote(r.id+"__redo", r.id+"__redo__verdict", jobstypes.RedoVerdictInvalid)
				r.adjudicate()
			},
		},
		{
			// Released, then upheld by the authority: msg_server_dispute.go::ResolveDispute has no slash record to
			// reverse and nothing retained to refund, so it slashes and refunds nothing. The bond comes back with
			// the reward min(bond, treasury), paid out of the treasury share this fee left at the release (the
			// treasury starts empty). The primary keeps its pay, and under the open phase its held pay too: the
			// bench measures the primary's held pay grown by the share of its pay and no forfeit, an upheld dispute
			// on a released job takes none of it.
			name: "optimistic/released_then_ResolveDispute_upheld", id: "fcrlu", mode1: true, fee: 10007,
			tune: sampleAt500, marker: "+resolved", want: fcFinal,
			apart: func(r *fcRun) fcApart { return fcApart{disputer: min(bond(r), fcFinal(r.p, r.fee).treasury)} },
			drive: func(r *fcRun) {
				r.settle()
				if !r.lotteryReleased() {
					return
				}
				r.pickDisputer()
				r.dispute()
				r.resolve(true)
			},
		},
		{
			// Released, then rejected by the authority: the bond goes to the treasury, and the release
			// ResolveDispute calls finds nothing retained.
			name: "optimistic/released_then_ResolveDispute_rejected", id: "fcrlr", mode1: true, fee: 10007,
			tune: sampleAt500, marker: "+resolved", want: fcFinal, apart: bondConfiscated,
			drive: func(r *fcRun) {
				r.settle()
				if !r.lotteryReleased() {
					return
				}
				r.pickDisputer()
				r.dispute()
				r.resolve(false)
			},
		},
		{
			// Released, then the redo jury votes the primary's answer valid (`<id>__redo__verdict__<juror>`, G154):
			// msg_server_adjudicate.go::AdjudicateDispute finds no cheat, the bond goes to the treasury and the
			// release finds nothing retained.
			name: "optimistic/released_then_AdjudicateDispute_vindicated", id: "fcrlv", mode1: true, fee: 10007,
			tune: sampleAt500, marker: "+resolved+adjudicated", want: fcFinal, apart: bondConfiscated,
			drive: func(r *fcRun) {
				r.settle()
				if !r.lotteryReleased() {
					return
				}
				r.pickDisputer()
				r.dispute()
				r.vote(r.id+"__redo", r.id+"__redo__verdict", jobstypes.RedoVerdictValid)
				r.adjudicate()
			},
		},
		{
			name: "open/expireUnservedJob_refund", id: "fcexp", mode1: true, fee: 10007,
			marker: "+expired+refunded", want: fcRefund,
			drive: func(r *fcRun) { r.until("+expired+refunded", 110) },
		},
	}
}

// fcStart starts two chains, sets the row's parameters and registers twenty bonded, declared judges. With
// the open phase (open), the miners register under the phase in the redundant mode, are paid by the warm-up
// (fcRun.warmUp), and the row's parameters, the phase armed, are set after it.
func fcStart(t *testing.T, state []byte, validators *cmttypes.ValidatorSet, actors []sanctionActor, byID map[string]sanctionActor,
	row fcRow, attempt int, open bool) *fcRun {
	t.Helper()
	a := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	b := startGuardChain(t, newGuardApp(t, dbm.NewMemDB()), guardChainID, guardStart, state, validators)
	set := func(p jobstypes.Params) {
		appRequireSettable(t, p)
		for _, c := range []*guardChain{a, b} {
			require.NoError(t, c.app.JobsKeeper.Params.Set(c.headCtx(), p))
		}
	}
	p := fcParams(row.mode1)
	if open {
		fcOpenPhase(&p)
		require.Less(t, uint64(fcStake), p.MinStake, "premise: the open phase welcomes every miner of the bench")
		w := fcParams(false)
		fcOpenPhase(&w)
		set(w)
	}
	if row.tune != nil {
		row.tune(&p)
	}
	appRequireSettable(t, p)
	if !open {
		set(p)
	}
	r := &fcRun{t: t, a: a, b: b, byID: byID, miners: actors[:20], client: actors[20], p: p,
		id: fmt.Sprintf("%s%d", row.id, attempt), fee: row.fee}
	var msgs []sanctionMessage
	for _, m := range r.miners {
		msgs = append(msgs,
			sanctionMessage{m, &jobstypes.MsgCreateMiner{Creator: m.address, Operator: m.address, MinerId: m.id, Stake: fcStake, EncPubkey: fcEncPubkey}})
		if !row.undeclared {
			msgs = append(msgs, sanctionMessage{m, &jobstypes.MsgDeclareJudge{Creator: m.address, MinerId: m.id, Judge: true}})
		}
	}
	r.block(msgs...)
	if open {
		w := fcParams(false)
		fcOpenPhase(&w)
		r.warmUp(w)
		set(p)
	}
	return r
}

// fcCheck measures the row and holds it to its split.
func fcCheck(t *testing.T, r *fcRun, row fcRow, before, after fcLedger) {
	t.Helper()
	d := func(addr string) int64 { return after.bal[addr] - before.bal[addr] }
	jobsAddr := authtypes.NewModuleAddress(jobstypes.ModuleName).String()
	feeCollector := authtypes.NewModuleAddress(authtypes.FeeCollectorName).String()
	distribution := authtypes.NewModuleAddress(distrtypes.ModuleName).String()
	emission := authtypes.NewModuleAddress(emissiontypes.ModuleName).String()
	fee := int64(r.fee)
	want := row.want(r.p, r.fee)
	var apart fcApart
	if row.apart != nil {
		apart = row.apart(r)
	}
	var g90 int64
	if row.g90 != nil {
		g90 = int64(row.g90(r.p, r.fee))
	}
	require.Zero(t, before.treasury, "premise: the treasury starts empty, so every reward min(bond, treasury) is the row's own arithmetic")

	// The legs that are not the fee, each on its own: every bond, by miner, and the disputer's wallet.
	stakes, wantStakes := map[string]int64{}, map[string]int64{}
	for _, l := range []fcLedger{before, after} {
		for id := range l.stake {
			if n := after.stake[id] - before.stake[id]; n != 0 {
				stakes[id] = n
			}
		}
	}
	for id, n := range apart.stake {
		if n != 0 {
			wantStakes[id] = n
		}
	}
	// The held pay of each miner, by miner: the share the job's pay queued, plus what a sanction forfeited.
	helds := map[string]int64{}
	for _, l := range []fcLedger{before, after} {
		for id := range l.held {
			if n := after.held[id] - before.held[id]; n != 0 {
				helds[id] = n
			}
		}
	}

	known := map[string]bool{r.client.address: true, fcTeam.String(): true, jobsAddr: true,
		feeCollector: true, distribution: true, emission: true}
	var miners int64
	paid, wallets := map[string]int64{}, map[string]int64{}
	for _, m := range r.miners {
		known[m.address] = true
		if m.address == r.disputer.address {
			continue
		}
		// The fee's part of a miner's pay: its wallet, and the held pay the pay queued, which is the change
		// of its held pay net of what a sanction forfeited (apart.held).
		if dm := d(m.address) + helds[m.id] - apart.held[m.id]; dm != 0 || d(m.address) != 0 {
			paid[m.id], wallets[m.id] = dm, d(m.address)
			miners += dm
		}
	}
	wantHelds := map[string]int64{}
	for _, m := range r.miners {
		n := apart.held[m.id]
		if _, ok := paid[m.id]; ok {
			n += r.heldShare(want.perWinner)
		}
		if n != 0 {
			wantHelds[m.id] = n
		}
	}
	security := after.security - before.security
	got := fcSplit{
		miner:      miners,
		validators: d(feeCollector) + d(distribution) - security,
		team:       d(fcTeam.String()) + after.teamPool - before.teamPool,
		judges:     d(emission) + security,
		burned:     before.supply - after.supply,
		// The client's wallet moves by -fee at the open, by the refund, and by what a convicted miner's slash
		// returns to it; only the refund is the fee's.
		refunded: d(r.client.address) + fee - apart.fromBond,
		// The treasury counter also moves by the legs asserted above, none of which is the fee's.
		treasury: after.treasury - before.treasury - apart.treasury(),
	}
	t.Logf("path %s job %s fee %d", row.name, r.id, fee)
	t.Logf("  measured %s", got)
	t.Logf("  expected %s", want)
	t.Logf("  apart from the fee: bonds %v, held pay %v, disputer %+d, refunded from a slash %d, treasury %+d, G90 due %+d, security %+d",
		stakes, helds, d(r.disputer.address), apart.fromBond, apart.treasury(), after.dues-before.dues, security)

	require.Equal(t, wantStakes, stakes, "each bond moves by the slash or the restitution the path implies, and no other bond moves")
	require.Equal(t, wantHelds, helds, "each miner's held pay moves by the share of its pay and by the forfeit the path implies, and no other moves")
	require.Equal(t, apart.disputer, d(r.disputer.address), "the disputer's wallet moves by the bond rule of the path")
	// No held entry matured during the path: each one still waits, and none reached a stake or a wallet (the
	// two checks above would see that too).
	// Each one is owed to the miner's payee, its operator, and comes due held_pay_seconds after one of the pays
	// it holds, all made between guardStart and now (held_pay.go::queueHeldPay: a joined entry takes the later time).
	for _, e := range after.heldEntries {
		require.Greater(t, e.CompletionTime, after.now, "held entry %d of miner %s matured during the path", e.Seq, e.MinerId)
		require.Equal(t, r.byID[e.MinerId].address, e.Recipient, "held entry %d is owed to the payee of miner %s", e.Seq, e.MinerId)
		require.NotNil(t, r.p.OpenPhase, "a held entry with the open phase off")
		hold := int64(r.p.OpenPhase.HeldPaySeconds)
		require.GreaterOrEqual(t, e.CompletionTime, guardStart.Unix()+hold, "held entry %d comes due before held_pay_seconds", e.Seq)
		require.LessOrEqual(t, e.CompletionTime, after.now+hold, "held entry %d comes due after held_pay_seconds", e.Seq)
	}
	if r.p.OpenPhase != nil && r.p.OpenPhase.Enabled {
		require.Less(t, after.now, r.p.OpenPhase.EndTime, "premise: the open phase is still on at the end of the path")
	}

	require.Equal(t, fee, got.sum(), "conservation: the destinations of the fee add up to the fee, to the udndr")
	require.Equal(t, want, fcSplit{miner: got.miner, validators: got.validators, team: got.team, treasury: got.treasury,
		judges: got.judges, burned: got.burned, refunded: got.refunded, perWinner: want.perWinner}, "each destination receives its share")
	for mid, amt := range paid {
		require.Equal(t, want.perWinner, amt, "miner %s is paid its share or nothing", mid)
		require.Equal(t, want.perWinner-r.heldShare(want.perWinner), wallets[mid],
			"miner %s receives in its wallet its share less the held pay", mid)
		if row.mode1 {
			require.Equal(t, r.primary, mid, "only the optimistic primary is paid")
		}
	}
	require.Equal(t, got.judges, after.judgeFees-before.judgeFees, "every coin the emission module received is counted in JudgeFees")
	require.Equal(t, g90, after.dues-before.dues, "the G90 due, a Reserve debt kept out of the fee")
	require.Zero(t, after.validatorsPool-before.validatorsPool, "no legacy validators counter")
	require.Zero(t, after.minerLocked-before.minerLocked, "no legacy miner lock")
	require.Equal(t, before.surplus, after.surplus,
		"the jobs module neither keeps a coin without an owner nor names an owner for a coin it lacks")
	var moved int64
	for addr := range known {
		moved += d(addr)
	}
	for addr := range after.bal {
		if !known[addr] {
			require.Zero(t, d(addr), "account %s moved, outside every destination of the fee", addr)
		}
	}
	for addr := range before.bal {
		if !known[addr] {
			require.Zero(t, d(addr), "account %s moved, outside every destination of the fee", addr)
		}
	}
	require.Equal(t, after.supply-before.supply, moved, "the measured accounts carry the whole movement of the supply")

	job := r.job()
	require.Equal(t, r.fee, job.Fee, "the job's fee is the fee it was opened with")
	require.Contains(t, job.State, row.marker)
	if row.marker == "+paid+optimistic" {
		require.NotContains(t, job.State, "disputed")
	}
	ctx := r.a.headCtx()
	k := r.a.app.JobsKeeper
	for name, held := range map[string]collections.Map[string, uint64]{"HeldFee": k.HeldFee, "HeldBurn": k.HeldBurn,
		"HeldValidatorShare": k.HeldValidatorShare, "HeldTeamShare": k.HeldTeamShare,
		"HeldTreasuryShare": k.HeldTreasuryShare, "HeldJudgeShare": k.HeldJudgeShare} {
		has, err := held.Has(ctx, r.id)
		require.NoError(t, err)
		require.False(t, has, "%s still retains part of a terminal job", name)
	}
	pending, err := k.PendingHeldRelease.Has(ctx, r.id)
	require.NoError(t, err)
	require.False(t, pending, "no release left to retry")
}

func TestFeeConservationOnEveryTerminalPath(t *testing.T) { fcRunAll(t, false) }

// TestFeeConservationUnderTheOpenPhaseHeldPay runs every path with the open phase armed at the mainnet values
// (fcOpenPhase, G120): each pay to a miner is half in its wallet and half held (held_pay.go::payMinerShare),
// a conviction forfeits the held pay and a restitution gives it back, and the fee still ends, to the udndr,
// in the destinations of its split.
func TestFeeConservationUnderTheOpenPhaseHeldPay(t *testing.T) { fcRunAll(t, true) }

func fcRunAll(t *testing.T, open bool) {
	state, validators, actors, byID := sanctionGenesis(t)
	for _, row := range fcRows() {
		t.Run(row.name, func(t *testing.T) {
			for attempt := 0; ; attempt++ {
				require.Less(t, attempt, 8, "eight job ids in a row drawn by a 500 bps lottery")
				r := fcStart(t, state, validators, actors, byID, row, attempt, open)
				before := fcSnapshot(t, r.a)
				r.heldBefore = before.held
				r.block(r.clientSends(&jobstypes.MsgOpenJob{Creator: r.client.address, JobId: r.id, Fee: r.fee}))
				row.drive(r)
				if r.retry {
					t.Logf("job %s drawn by the lottery: rerun under the next id", r.id)
					r.a.app.Close()
					r.b.app.Close()
					continue
				}
				fcCheck(t, r, row, before, fcSnapshot(t, r.a))
				require.Equal(t, r.a.app.LastCommitID().Hash, r.b.app.LastCommitID().Hash)
				r.a.app.Close()
				r.b.app.Close()
				return
			}
		})
	}
}
