package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobskeeper "github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

const (
	// sanctionSealedPhaseDivisor divides the table's phase lengths and unwind bound in the sanction and VRF
	// replays, so that a jury of two rounds, a redo jury and two presence epochs fit before the expiry job of
	// app/sanction_replay_test.go::sanctionScenario falls due, and within the budget of the replay steps
	// (chain/Makefile::chain-checks). app/sanction_mainnet_replay_test.go::TestSanctionSealedRealLengthReplay
	// runs the same stages undivided.
	sanctionSealedPhaseDivisor = 30
	// sanctionRedoAuditSampleBps is the lowest audit rate x/jobs/types/params.go::Params.Validate accepts in
	// optimistic mode (audit_sample_bps >= 500): the redo stage needs a job the lottery leaves unselected.
	sanctionRedoAuditSampleBps = 500
	// sanctionRedoCandidates is how many jobs the redo stage settles at that rate. All of them selected has a
	// probability of 0.05^4 per run, and the replay then fails on its premise instead of passing without a
	// redo jury.
	sanctionRedoCandidates = 4
	// sanctionRedoAudited settles alone one block before the candidates, and its lottery runs at
	// audit_sample_bps 10000: audit_sampling.go::auditDraw is below 10000 whatever the seed, so a jury the
	// lottery selects runs beside the redo jury in every replay.
	sanctionRedoAudited = "sealed-redo-audited"
	// sanctionOpenPhaseMinStake is the min_stake of the open-phase stage. With the open phase on,
	// x/jobs/types/params_stake.go::validateEpoch16 keeps min_stake at or above
	// stake.zero_stake_draw_weight_udndr, 5 000 000 in the default stake params, and every actor of
	// app/sanction_replay_test.go::sanctionGenesis holds 10 000 000, enough to stake up to it.
	sanctionOpenPhaseMinStake = 5_000_000

	sanctionSealedJobConviction  = "sealed-conviction"
	sanctionSealedJobVindication = "sealed-vindication"
	sanctionSealedJobUnwound     = "sealed-unwound"
)

// sanctionTable is the entries of the mainnet genesis table, read as
// app/modelregistry_price_cap_test.go::TestModelPriceCapIsTheTableSupply reads it: DENDRA_MAINNET_TABLE when it
// is set, and otherwise dendra/onchain-staging/mainnet-genesis-table.json in this tree. The public tree has no
// dendra/onchain-staging, and there alone the table is nil. A tree that holds the directory without the table,
// an entry the replay reads that is missing or still to decide, or a value of the wrong type is red.
type sanctionTable map[string]map[string]json.RawMessage

func sanctionMainnetTable(t *testing.T) sanctionTable {
	t.Helper()
	path := os.Getenv("DENDRA_MAINNET_TABLE")
	if path == "" {
		staging := filepath.Join("..", "..", "dendra", "onchain-staging")
		if _, err := os.Stat(staging); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		path = filepath.Join(staging, "mainnet-genesis-table.json")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "the mainnet genesis table")
	var tab struct {
		Entries sanctionTable `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab), path)
	require.NotEmpty(t, tab.Entries, "%s has no entries", path)
	return tab.Entries
}

func (tab sanctionTable) value(t *testing.T, key string) json.RawMessage {
	t.Helper()
	entry, ok := tab[key]
	require.True(t, ok, "the mainnet table has no entry %s", key)
	v, ok := entry["value"]
	require.True(t, ok, "the mainnet table entry %s holds no value (still to decide)", key)
	return v
}

// number reads an entry written as a string of digits, as the binary writes an integer.
func (tab sanctionTable) number(t *testing.T, key string) uint64 {
	t.Helper()
	var s string
	require.NoError(t, json.Unmarshal(tab.value(t, key), &s), "%s is written as a string of digits", key)
	n, err := strconv.ParseUint(s, 10, 64)
	require.NoError(t, err, key)
	return n
}

func (tab sanctionTable) flag(t *testing.T, key string) bool {
	t.Helper()
	var b bool
	require.NoError(t, json.Unmarshal(tab.value(t, key), &b), "%s is a boolean", key)
	return b
}

func (tab sanctionTable) word(t *testing.T, key string) string {
	t.Helper()
	var s string
	require.NoError(t, json.Unmarshal(tab.value(t, key), &s), "%s is a string", key)
	return s
}

// sanctionJudgePay is the judges' pay of one presence epoch, as x/emission/keeper/judge_pay.go documents it
// (judgesOwed, payouts): a budget of the judges' fees and a complement from the Reserve, judge_complement_bps of
// the fees at the decay factor and at most judge_pay_cap_per_epoch less the fees, the budget itself at most the
// cap, shared by seat units times weight, each share rounded down.
func sanctionJudgePay(fees, factor uint64, pp emissiontypes.PresenceParams, shares map[string]uint64) map[string]uint64 {
	total := sdkmath.ZeroInt()
	for _, s := range shares {
		total = total.Add(sdkmath.NewIntFromUint64(s))
	}
	out := map[string]uint64{}
	if !total.IsPositive() {
		return out
	}
	complement := sdkmath.NewIntFromUint64(fees).MulRaw(int64(pp.JudgeComplementBps)).Mul(sdkmath.NewIntFromUint64(factor)).
		Quo(sdkmath.NewIntFromUint64(10000 * emissiontypes.FactorOne))
	room := sdkmath.ZeroInt()
	if pp.JudgePayCapPerEpoch > fees {
		room = sdkmath.NewIntFromUint64(pp.JudgePayCapPerEpoch - fees)
	}
	budget := sdkmath.MinInt(sdkmath.NewIntFromUint64(fees).Add(sdkmath.MinInt(complement, room)), sdkmath.NewIntFromUint64(pp.JudgePayCapPerEpoch))
	for mid, s := range shares {
		if amt := budget.Mul(sdkmath.NewIntFromUint64(s)).Quo(total); amt.IsPositive() {
			out[mid] = amt.Uint64()
		}
	}
	return out
}

// sanctionGPUPay is one miner's GPU presence over a whole window, as x/emission/keeper/presence.go::gpuClaims
// documents it: the epoch rate at the decay factor (gpuRate), times the stake that counts, bounded by
// gpu_stake_cap, over the cap.
func sanctionGPUPay(pp emissiontypes.PresenceParams, factor, counted uint64) uint64 {
	rate := sdkmath.NewIntFromUint64(pp.GpuRatePerEpoch).Mul(sdkmath.NewIntFromUint64(factor)).Quo(sdkmath.NewIntFromUint64(emissiontypes.FactorOne))
	return rate.Mul(sdkmath.NewIntFromUint64(min(counted, pp.GpuStakeCap))).Quo(sdkmath.NewIntFromUint64(pp.GpuStakeCap)).Uint64()
}

// sanctionAgree reads one value on both nodes and requires them equal: the replay compares hashes, this
// compares meanings.
func sanctionAgree[T any](t *testing.T, nodes []*guardChain, what string, read func(c *guardChain) T) T {
	t.Helper()
	first := read(nodes[0])
	for i, c := range nodes[1:] {
		require.Equal(t, first, read(c), "node %d reads the same %s as node 0", i+1, what)
	}
	return first
}

// sealedReplay holds what every stage of the sealed scenario shares.
type sealedReplay struct {
	t       *testing.T
	a, b    *guardChain
	nodes   []*guardChain
	actors  []sanctionActor
	byID    map[string]sanctionActor
	block   func(*testing.T, *guardChain, *guardChain, ...sanctionMessage)
	tab     sanctionTable
	client  sanctionActor
	chainID string
}

func (r *sealedReplay) salt(key, mid string, round uint64) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("sealed replay salt|%s|%s|%d", key, mid, round)))
	return hex.EncodeToString(sum[:])
}

func (r *sealedReplay) seal(jury jobstypes.JuryKind, id, mid string, round uint64, vote jobstypes.VerdictVote) sanctionMessage {
	key, ok := jobstypes.JuryKeyOf(id, jury)
	require.True(r.t, ok)
	miner := r.byID[mid]
	return sanctionMessage{miner, &jobstypes.MsgSealVerdict{Creator: miner.address, JobId: id, MinerId: mid, Jury: jury,
		Round: round, Seal: jobstypes.SealOf(r.chainID, id, mid, jury, round, vote, r.salt(key, mid, round))}}
}

func (r *sealedReplay) reveal(jury jobstypes.JuryKind, id, mid string, round uint64, vote jobstypes.VerdictVote) sanctionMessage {
	key, ok := jobstypes.JuryKeyOf(id, jury)
	require.True(r.t, ok)
	miner := r.byID[mid]
	return sanctionMessage{miner, &jobstypes.MsgRevealVerdict{Creator: miner.address, JobId: id, MinerId: mid, Jury: jury,
		Round: round, Vote: vote, Salt: r.salt(key, mid, round)}}
}

func (r *sealedReplay) jury(key string) []string {
	r.t.Helper()
	raw := sanctionAgree(r.t, r.nodes, "jury "+key, func(c *guardChain) string {
		v, err := c.app.JobsKeeper.AuditCommittee.Get(c.headCtx(), key)
		require.NoError(r.t, err, "jury %s", key)
		return v
	})
	return strings.Split(raw, ",")
}

func (r *sealedReplay) round(key string) jobstypes.VerdictRound {
	r.t.Helper()
	return sanctionAgree(r.t, r.nodes, "round of "+key, func(c *guardChain) jobstypes.VerdictRound {
		v, err := c.app.JobsKeeper.VerdictRounds.Get(c.headCtx(), key)
		require.NoError(r.t, err, "round of %s", key)
		return v
	})
}

func (r *sealedReplay) job(c *guardChain, id string) jobstypes.Job {
	r.t.Helper()
	j, err := c.app.JobsKeeper.Job.Get(c.headCtx(), id)
	require.NoError(r.t, err)
	return j
}

func (r *sealedReplay) stake(c *guardChain, mid string) uint64 {
	r.t.Helper()
	m, err := c.app.JobsKeeper.Miner.Get(c.headCtx(), mid)
	require.NoError(r.t, err)
	return m.Stake
}

func (r *sealedReplay) balance(c *guardChain, actor sanctionActor) sdkmath.Int {
	return c.app.BankKeeper.GetBalance(c.headCtx(), sdk.AccAddress(actor.key.PubKey().Address()), "udndr").Amount
}

func (r *sealedReplay) missed(c *guardChain, mid string) uint64 {
	n, err := c.app.JobsKeeper.MinerMissedDraws.Get(c.headCtx(), mid)
	if err != nil {
		return 0
	}
	return n
}

func (r *sealedReplay) heldFee(c *guardChain, id string) (uint64, bool) {
	r.t.Helper()
	h, err := c.app.JobsKeeper.HeldFee.Get(c.headCtx(), id)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, false
	}
	require.NoError(r.t, err)
	return h, true
}

func (r *sealedReplay) until(h int64) {
	r.t.Helper()
	for r.a.app.LastBlockHeight() < h {
		r.block(r.t, r.a, r.b)
	}
	require.Equal(r.t, h, r.a.app.LastBlockHeight())
}

func (r *sealedReplay) setJobs(p jobstypes.Params) {
	r.t.Helper()
	require.NoError(r.t, p.Validate())
	for _, c := range r.nodes {
		require.NoError(r.t, c.app.JobsKeeper.Params.Set(c.headCtx(), p))
	}
}

func (r *sealedReplay) setEmission(ep emissiontypes.Params) {
	r.t.Helper()
	require.NoError(r.t, ep.Validate())
	for _, c := range r.nodes {
		require.NoError(r.t, c.app.EmissionKeeper.Params.Set(c.headCtx(), ep))
	}
}

// units is the judge seat units counted since the last presence epoch (x/jobs/keeper/judge_pay.go::noteJudgeSeat).
func (r *sealedReplay) units() map[string]uint64 {
	r.t.Helper()
	return sanctionAgree(r.t, r.nodes, "judge seat units", func(c *guardChain) map[string]uint64 {
		out := map[string]uint64{}
		require.NoError(r.t, c.app.JobsKeeper.JudgeSeatUnits.Walk(c.headCtx(), nil, func(mid string, n uint64) (bool, error) {
			out[mid] = n
			return false, nil
		}))
		return out
	})
}

// heldOf is the pay held for the miner in x/jobs: its Held entries of the unbonding queue
// (x/jobs/keeper/held_pay.go::queueHeldPay).
func (r *sealedReplay) heldOf(mid string) uint64 {
	r.t.Helper()
	return sanctionAgree(r.t, r.nodes, "held pay of "+mid, func(g *guardChain) uint64 {
		var sum uint64
		rng := collections.NewPrefixedPairRange[string, uint64](mid)
		require.NoError(r.t, g.app.JobsKeeper.UnbondingByMiner.Walk(g.headCtx(), rng, func(k collections.Pair[string, uint64]) (bool, error) {
			e, err := g.app.JobsKeeper.UnbondingQueue.Get(g.headCtx(), k.K2())
			if err != nil {
				return true, err
			}
			if e.Held {
				sum += e.Amount
			}
			return false, nil
		}))
		return sum
	})
}

func (r *sealedReplay) dues() map[string]uint64 {
	r.t.Helper()
	return sanctionAgree(r.t, r.nodes, "unwound dues", func(c *guardChain) map[string]uint64 {
		out := map[string]uint64{}
		require.NoError(r.t, c.app.JobsKeeper.UnwoundHonestDue.Walk(c.headCtx(), nil, func(mid string, amt uint64) (bool, error) {
			out[mid] = amt
			return false, nil
		}))
		return out
	})
}

func (r *sealedReplay) emissionItem(what string, item func(c *guardChain) (uint64, error)) uint64 {
	r.t.Helper()
	return sanctionAgree(r.t, r.nodes, what, func(c *guardChain) uint64 {
		v, err := item(c)
		if errors.Is(err, collections.ErrNotFound) {
			return 0
		}
		require.NoError(r.t, err, what)
		return v
	})
}

func (r *sealedReplay) judgeFees() uint64 {
	return r.emissionItem("judge fees", func(c *guardChain) (uint64, error) { return c.app.EmissionKeeper.JudgeFees.Get(c.headCtx()) })
}

func (r *sealedReplay) factor() uint64 {
	return r.emissionItem("decay factor", func(c *guardChain) (uint64, error) {
		return c.app.EmissionKeeper.PresenceFactorPpm(c.headCtx())
	})
}

func (r *sealedReplay) lastEpoch() uint64 {
	return r.emissionItem("last epoch", func(c *guardChain) (uint64, error) { return c.app.EmissionKeeper.LastEpoch.Get(c.headCtx()) })
}

// welcomesRevoked is the miners holding a withdrawn welcome (x/jobs/keeper/stake.go::revokeWelcome), the same on
// both nodes.
func (r *sealedReplay) welcomesRevoked() map[string]bool {
	r.t.Helper()
	return sanctionAgree(r.t, r.nodes, "withdrawn welcomes", func(c *guardChain) map[string]bool {
		out := map[string]bool{}
		require.NoError(r.t, c.app.JobsKeeper.WelcomeRevoked.Walk(c.headCtx(), nil, func(k collections.Pair[string, string]) (bool, error) {
			out[k.K1()] = true
			return false, nil
		}))
		return out
	})
}

// minerBalances is every miner's balance on node 0; the epoch checks compare both nodes to it.
func (r *sealedReplay) minerBalances() map[string]sdkmath.Int {
	out := map[string]sdkmath.Int{}
	for _, miner := range r.actors[:20] {
		out[miner.id] = r.balance(r.a, miner)
	}
	return out
}

// presenceParams is the emission model of the mainnet table, with the replay's epoch length. The governance and
// validator gate entries stay off: both need emission.params.project_addresses, which the table leaves to decide.
func (r *sealedReplay) presenceParams(epochBlocks uint64) emissiontypes.Params {
	t, tab := r.t, r.tab
	model, ok := emissiontypes.EmissionModel_value[tab.word(t, "emission.params.model")]
	require.True(t, ok, "emission.params.model names a known model")
	pp := &emissiontypes.PresenceParams{
		GpuEnabled:              tab.flag(t, "emission.params.presence.gpu_enabled"),
		GpuRatePerEpoch:         tab.number(t, "emission.params.presence.gpu_rate_per_epoch"),
		GpuStakeCap:             tab.number(t, "emission.params.presence.gpu_stake_cap"),
		DelegatorEnabled:        tab.flag(t, "emission.params.presence.delegator_enabled"),
		DelegatorRateBpsPerYear: tab.number(t, "emission.params.presence.delegator_rate_bps_per_year"),
		DecayEnabled:            tab.flag(t, "emission.params.presence.decay_enabled"),
		PeriodEpochs:            tab.number(t, "emission.params.presence.period_epochs"),
		PeriodsPerYear:          tab.number(t, "emission.params.presence.periods_per_year"),
		DecayBps:                tab.number(t, "emission.params.presence.decay_bps"),
		FloorPpm:                tab.number(t, "emission.params.presence.floor_ppm"),
		BrakeEnabled:            tab.flag(t, "emission.params.presence.brake_enabled"),
		BrakeThresholdBps:       tab.number(t, "emission.params.presence.brake_threshold_bps"),
		BrakeDecayBps:           tab.number(t, "emission.params.presence.brake_decay_bps"),
		OutflowCapBpsPerYear:    tab.number(t, "emission.params.presence.outflow_cap_bps_per_year"),
		SweepEnabled:            tab.flag(t, "emission.params.presence.sweep_enabled"),
		JudgeComplementBps:      tab.number(t, "emission.params.presence.judge_complement_bps"),
		JudgePayCapPerEpoch:     tab.number(t, "emission.params.presence.judge_pay_cap_per_epoch"),
	}
	return emissiontypes.Params{
		ReserveReleaseBps: tab.number(t, "emission.params.reserve_release_bps"),
		WorkSplitBps:      tab.number(t, "emission.params.work_split_bps"),
		AvailSplitBps:     tab.number(t, "emission.params.avail_split_bps"),
		WorkGateBps:       tab.number(t, "emission.params.work_gate_bps"),
		EpochBlocks:       epochBlocks,
		Model:             emissiontypes.EmissionModel(model),
		Presence:          pp,
	}
}

// sanctionSealedScenario replays, on the mainnet table's jury (dendra/onchain-staging/mainnet-genesis-table.json),
// the jury paths the mainnet accepts, with the phases divided by sanctionSealedPhaseDivisor. The public tree has
// no table, and there the stage is skipped and says so.
func sanctionSealedScenario(t *testing.T, a, b *guardChain, actors []sanctionActor, byID map[string]sanctionActor,
	block func(*testing.T, *guardChain, *guardChain, ...sanctionMessage), p jobstypes.Params) {
	t.Helper()
	tab := sanctionMainnetTable(t)
	if tab == nil {
		t.Logf("SKIPPED: the sealed stage reads the mainnet table, and dendra/onchain-staging is not in this tree")
		return
	}
	sanctionSealedScenarioAt(t, a, b, actors, byID, block, p, tab, sanctionSealedPhaseDivisor)
}

// sanctionSealedScenarioAt replays the jury paths the mainnet accepts, on the table's jury and judge pay, with
// the phase lengths and the unwind bound divided by divisor (1: the table's lengths):
//   - sealed verdicts (app/genesis_mainnet_judges.go::checkMainnetJudges refuses a genesis without them), a
//     replacement round and G90 armed. Three audits run side by side on juries of fifteen: a conviction, every
//     seat sealed in round 1 and the majority invalid (hard slash, client refunded); a vindication short of the
//     bar after round 1, whose mute seats are billed, retired and replaced, the replacements voting in round 2
//     (the held fee goes to the primary); an audit that finishes its last round below the bar with only valid
//     votes (unwound to the client, the primary owed G90, x/jobs/keeper/judge_pay.go::unwoundHonestDue);
//   - the judges paid by presence, as the table sets it (R273): judge_share_bps retained at settlement, one seat
//     unit per judgement revealed, no weight list, and a presence epoch that pays every unit at one rate and the
//     G90 due (x/emission/keeper/judge_pay.go); in the open-phase stage, half of the seat pay of a judge below
//     the judge's minimum is held (x/jobs/keeper/judge_pay.go::PayJudgeSeat, open_phase.held_pay_bps);
//   - a human dispute on a job the lottery left unselected, judged by a sealed redo jury and concluded at its
//     deadline with no transaction (x/jobs/keeper/audit_round.go::concludeSealedRedo, called by
//     audit_sampling.go::resolveDisputedAudit);
//   - the open phase at min_stake 5 000 000 behind the registration cap, and a presence epoch whose GPU pay
//     reads x/jobs/keeper/stake.go::welcomeWithheld from presence_source.go::GPUPresence: a miner that took a
//     place in the cap counts for the floor, one that never did or whose welcome a conviction withdrew counts
//     for the smaller of the floor and its stake.
//
// Every block goes through `block`, which compares both nodes' responses, and every outcome is read on both
// nodes: each path is proven reached by a state read, not only by equal hashes.
func sanctionSealedScenarioAt(t *testing.T, a, b *guardChain, actors []sanctionActor, byID map[string]sanctionActor,
	block func(*testing.T, *guardChain, *guardChain, ...sanctionMessage), p jobstypes.Params, tab sanctionTable, divisor uint64) {
	t.Helper()
	r := &sealedReplay{t: t, a: a, b: b, nodes: []*guardChain{a, b}, actors: actors, byID: byID, block: block, tab: tab,
		client: actors[20], chainID: a.app.ChainID()}
	commitBlocks := tab.number(t, "jobs.params.verdict_commit_blocks")
	revealBlocks := tab.number(t, "jobs.params.verdict_reveal_blocks")
	unwindBlocks := tab.number(t, "jobs.params.audit_unwind_blocks")
	require.NotZero(t, commitBlocks/divisor, "the divided commit phase lasts at least a block")
	require.NotZero(t, revealBlocks/divisor, "the divided reveal phase lasts at least a block")
	p.SealedVerdicts = tab.flag(t, "jobs.params.sealed_verdicts")
	p.VerdictCommitBlocks = commitBlocks / divisor
	p.VerdictRevealBlocks = revealBlocks / divisor
	p.AuditUnwindBlocks = unwindBlocks / divisor
	p.AuditMaxRounds = tab.number(t, "jobs.params.audit_max_rounds")
	p.AuditMinQuorum = tab.number(t, "jobs.params.audit_min_quorum")
	p.AuditCommitteeDrawSize = tab.number(t, "jobs.params.audit_committee_draw_size")
	p.UnwoundHonestPayBps = tab.number(t, "jobs.params.unwound_honest_pay_bps")
	mode, ok := jobstypes.JudgePayMode_value[tab.word(t, "jobs.params.judge_pay_mode")]
	require.True(t, ok, "jobs.params.judge_pay_mode names a known mode")
	p.JudgePayMode = jobstypes.JudgePayMode(mode)
	require.Equal(t, jobstypes.JudgePayMode_JUDGE_PAY_MODE_PRESENCE, p.JudgePayMode, "premise: the table pays every seat at one rate")
	p.JudgeShareBps = tab.number(t, "jobs.params.judge_share_bps")
	require.NotZero(t, p.JudgeShareBps)
	p.JudgeWeightsSigner = tab.word(t, "jobs.params.judge_weights_signer")
	require.Empty(t, p.JudgeWeightsSigner, "premise: the presence mode reads no weight list")
	require.NoError(t, p.Validate())
	raw, err := a.app.AppCodec().MarshalJSON(&p)
	require.NoError(t, err)
	require.NoError(t, checkMainnetJudges(raw), "the replayed jury is one a mainnet genesis accepts")
	r.setJobs(p)
	seats := int(p.AuditCommitteeDrawSize)
	maxRounds := p.AuditMaxRounds
	quorum := int(p.AuditMinQuorum)

	client := r.client
	jobIDs := []string{sanctionSealedJobConviction, sanctionSealedJobVindication, sanctionSealedJobUnwound}
	nodes := r.nodes
	audit := jobstypes.JuryKind_JURY_KIND_AUDIT
	seal := func(id, mid string, round uint64, vote jobstypes.VerdictVote) sanctionMessage {
		return r.seal(audit, id, mid, round, vote)
	}
	reveal := func(id, mid string, round uint64, vote jobstypes.VerdictVote) sanctionMessage {
		return r.reveal(audit, id, mid, round, vote)
	}
	jury, round, job, stake, balance, missed, until := r.jury, r.round, r.job, r.stake, r.balance, r.missed, r.until
	paidUnits := map[string]uint64{} // the seat units the replay expects, one per valid or invalid reveal
	countReveal := func(mid string, vote jobstypes.VerdictVote) {
		if vote == jobstypes.VerdictVote_VERDICT_VOTE_VALID || vote == jobstypes.VerdictVote_VERDICT_VOTE_INVALID {
			paidUnits[mid]++
		}
	}

	// The work: three jobs, one primary each, settled optimistically and held in full (hold_bps 10000).
	var messages []sanctionMessage
	for _, id := range jobIDs {
		messages = append(messages, sanctionMessage{client, &jobstypes.MsgOpenJob{Creator: client.address, JobId: id, Fee: 1000}})
	}
	block(t, a, b, messages...)
	block(t, a, b)
	primary := map[string]string{}
	messages = nil
	for _, id := range jobIDs {
		q, err := jobskeeper.NewQueryServerImpl(a.app.JobsKeeper).AssignedCommittee(a.headCtx(), &jobstypes.QueryAssignedCommitteeRequest{JobId: id})
		require.NoError(t, err)
		require.NotEmpty(t, q.Members)
		primary[id] = q.Members[0]
		miner := byID[primary[id]]
		messages = append(messages, sanctionMessage{miner, &jobstypes.MsgCreateCommit{Creator: miner.address, JobId: id + "__" + primary[id], ResultCommit: appEmbeddingHashOf("1,2,3"), AnswerHash: appTestAnswerHash}})
	}
	block(t, a, b, messages...)
	messages = nil
	for _, id := range jobIDs {
		messages = append(messages, sanctionMessage{client, &jobstypes.MsgSettleSemantic{Creator: client.address, JobId: id}})
	}
	block(t, a, b, messages...)
	// The judges' share is retained at settlement (msg_server_settle_semantic.go::SettleSemantic).
	judgeShare := uint64(1000) * p.JudgeShareBps / 10000
	held := map[string]uint64{}
	for _, id := range jobIDs {
		for i, c := range nodes {
			h, err := c.app.JobsKeeper.HeldFee.Get(c.headCtx(), id)
			require.NoError(t, err)
			require.NotZero(t, h)
			if i == 0 {
				held[id] = h
			}
			require.Equal(t, held[id], h)
			share, err := c.app.JobsKeeper.HeldJudgeShare.Get(c.headCtx(), id)
			require.NoError(t, err, "node %d: the judges' share of %s is retained", i, id)
			require.Equal(t, judgeShare, share, "node %d", i)
		}
	}
	clientBefore := balance(a, client)
	minerBefore := make([]sdkmath.Int, 20)
	for i, miner := range actors[:20] {
		minerBefore[i] = balance(a, miner)
	}
	stakeBefore := map[string]uint64{}
	for _, id := range jobIDs {
		stakeBefore[id] = stake(a, primary[id])
	}
	feesBefore := r.judgeFees()

	// The lottery (audit_sample_bps 10000) draws the three juries in the next block, sealed from their
	// anchor (audit_sampling.go::runOptimisticAudit, audit_round.go::openSealedRound).
	block(t, a, b)
	anchor := a.app.LastBlockHeight()
	juries := map[string][]string{}
	for _, id := range jobIDs {
		juries[id] = jury(id)
		require.Len(t, juries[id], seats, "jury of %s", id)
		r := round(id)
		require.Equal(t, uint64(1), r.Round)
		require.Equal(t, anchor+int64(p.VerdictCommitBlocks), r.CommitEnd)
		require.Equal(t, r.CommitEnd+int64(p.VerdictRevealBlocks), r.RevealEnd)
		require.Equal(t, maxRounds, r.MaxRounds)
	}
	// antievasion.go::auditRelativeBar: the larger of audit_min_quorum and two thirds of the seats, rounded up.
	bar := (2*seats + 2) / 3
	require.Greater(t, bar, quorum, "premise: on fifteen seats the relative bar binds")

	// Round 1. Conviction: every seat seals, one valid, one abstain, the rest invalid. Vindication: one
	// seal short of the bar, all valid. Unwound: the G90 floor and one more, all valid.
	convictionVote := func(i int) jobstypes.VerdictVote {
		switch i {
		case 0:
			return jobstypes.VerdictVote_VERDICT_VOTE_VALID
		case 1:
			return jobstypes.VerdictVote_VERDICT_VOTE_ABSTAIN
		}
		return jobstypes.VerdictVote_VERDICT_VOTE_INVALID
	}
	sealedVindication := juries[sanctionSealedJobVindication][:bar-1]
	sealedUnwound := juries[sanctionSealedJobUnwound][:quorum+1]
	messages = nil
	for i, mid := range juries[sanctionSealedJobConviction] {
		messages = append(messages, seal(sanctionSealedJobConviction, mid, 1, convictionVote(i)))
	}
	for _, mid := range sealedVindication {
		messages = append(messages, seal(sanctionSealedJobVindication, mid, 1, jobstypes.VerdictVote_VERDICT_VOTE_VALID))
	}
	for _, mid := range sealedUnwound {
		messages = append(messages, seal(sanctionSealedJobUnwound, mid, 1, jobstypes.VerdictVote_VERDICT_VOTE_VALID))
	}
	block(t, a, b, messages...)

	// The end of the commit phase: the conviction holds every seal and keeps its jury; the two others are
	// below the bar, so their mute seats are billed and replaced by a fresh draw (closeCommitPhase).
	firstEnd := round(sanctionSealedJobConviction).CommitEnd
	until(firstEnd - 1)
	missedBefore := map[string]uint64{}
	for _, miner := range actors[:20] {
		missedBefore[miner.id] = missed(a, miner.id)
	}
	until(firstEnd)
	conviction := round(sanctionSealedJobConviction)
	require.Equal(t, uint64(1), conviction.Round, "a jury at the bar is not replaced")
	require.Equal(t, juries[sanctionSealedJobConviction], jury(sanctionSealedJobConviction))
	billed := map[string]uint64{}
	fresh := map[string][]string{}
	for _, id := range []string{sanctionSealedJobVindication, sanctionSealedJobUnwound} {
		r := round(id)
		require.Equal(t, uint64(2), r.Round, "%s opens a replacement round", id)
		require.Equal(t, firstEnd+int64(p.VerdictCommitBlocks), r.CommitEnd)
		require.Equal(t, r.CommitEnd+int64(p.VerdictRevealBlocks), r.RevealEnd)
		sealedCount := len(sealedVindication)
		if id == sanctionSealedJobUnwound {
			sealedCount = len(sealedUnwound)
		}
		mute := juries[id][sealedCount:]
		require.NotEmpty(t, r.Retired, "premise: the pool has a free judge to replace a mute seat of %s", id)
		require.LessOrEqual(t, len(r.Retired), len(mute))
		require.Equal(t, mute[:len(r.Retired)], r.Retired, "the first mute seats in anchored order leave")
		now := jury(id)
		require.Len(t, now, seats, "the jury keeps its size")
		require.Equal(t, juries[id][:sealedCount], now[:sealedCount], "the seals already made stay")
		fresh[id] = now[len(now)-len(r.Retired):]
		for _, mid := range fresh[id] {
			require.NotContains(t, juries[id], mid, "a replacement comes from outside the jury")
			require.NotEqual(t, primary[id], mid)
		}
		for _, mid := range r.Retired {
			billed[mid]++
		}
	}
	for _, miner := range actors[:20] {
		for i, c := range nodes {
			require.Equal(t, missedBefore[miner.id]+billed[miner.id], missed(c, miner.id), "node %d: a retired mute seat is billed as it leaves", i)
		}
	}
	require.GreaterOrEqual(t, len(sealedVindication)+len(fresh[sanctionSealedJobVindication]), bar,
		"premise: the replacements bring the vindication to the bar")

	// The conviction's reveal phase, and the replacements' seals in round 2.
	messages = nil
	for i, mid := range juries[sanctionSealedJobConviction] {
		messages = append(messages, reveal(sanctionSealedJobConviction, mid, 1, convictionVote(i)))
		countReveal(mid, convictionVote(i))
	}
	for _, mid := range fresh[sanctionSealedJobVindication] {
		messages = append(messages, seal(sanctionSealedJobVindication, mid, 2, jobstypes.VerdictVote_VERDICT_VOTE_VALID))
	}
	block(t, a, b, messages...)
	until(conviction.RevealEnd)

	// Round 2's reveal phase: the seals of both rounds open, each under its own round.
	second := round(sanctionSealedJobVindication)
	other := round(sanctionSealedJobUnwound)
	require.Equal(t, [2]int64{second.CommitEnd, second.RevealEnd}, [2]int64{other.CommitEnd, other.RevealEnd}, "both replacement rounds share their clock")
	until(second.CommitEnd)
	messages = nil
	for _, mid := range sealedVindication {
		messages = append(messages, reveal(sanctionSealedJobVindication, mid, 1, jobstypes.VerdictVote_VERDICT_VOTE_VALID))
		countReveal(mid, jobstypes.VerdictVote_VERDICT_VOTE_VALID)
	}
	for _, mid := range fresh[sanctionSealedJobVindication] {
		messages = append(messages, reveal(sanctionSealedJobVindication, mid, 2, jobstypes.VerdictVote_VERDICT_VOTE_VALID))
		countReveal(mid, jobstypes.VerdictVote_VERDICT_VOTE_VALID)
	}
	for _, mid := range sealedUnwound {
		messages = append(messages, reveal(sanctionSealedJobUnwound, mid, 1, jobstypes.VerdictVote_VERDICT_VOTE_VALID))
		countReveal(mid, jobstypes.VerdictVote_VERDICT_VOTE_VALID)
	}
	block(t, a, b, messages...)
	until(second.RevealEnd)

	g90 := held[sanctionSealedJobUnwound] * p.UnwoundHonestPayBps / 10000
	require.NotZero(t, g90)
	slashed := stakeBefore[sanctionSealedJobConviction] * p.SlashLeakBps / 10000
	require.NotZero(t, slashed)
	// The stakes: only the convicted primary loses slash_leak_bps (antievasion.go::slashCheatedPrimary).
	wantStake := map[string]uint64{}
	for _, id := range jobIDs {
		wantStake[primary[id]] = stakeBefore[id]
	}
	wantStake[primary[sanctionSealedJobConviction]] -= slashed
	for i, c := range nodes {
		convicted := job(c, sanctionSealedJobConviction)
		require.Contains(t, convicted.State, "resolved+clawed+quorum", "node %d", i)
		require.Equal(t, uint64(len(juries[sanctionSealedJobConviction])-1), convicted.AuditVoters, "node %d: the abstention answers and does not vote", i)
		require.Len(t, convicted.SlashRecords, 1, "node %d", i)
		require.Equal(t, primary[sanctionSealedJobConviction], convicted.SlashRecords[0].MinerId, "node %d", i)
		require.Equal(t, slashed, convicted.SlashRecords[0].Amount, "node %d", i)

		vindicated := job(c, sanctionSealedJobVindication)
		require.Contains(t, vindicated.State, "resolved+vindicated+quorum", "node %d", i)
		require.Empty(t, vindicated.SlashRecords, "node %d", i)
		require.Equal(t, uint64(len(sealedVindication)+len(fresh[sanctionSealedJobVindication])), vindicated.AuditVoters, "node %d: both rounds are tallied", i)

		unwound := job(c, sanctionSealedJobUnwound)
		require.Contains(t, unwound.State, "resolved+unwound", "node %d", i)
		require.NotContains(t, unwound.State, "clawed", "node %d", i)
		require.NotContains(t, unwound.State, "vindicated", "node %d", i)
		require.Empty(t, unwound.SlashRecords, "node %d", i)

		for mid, want := range wantStake {
			require.Equal(t, want, stake(c, mid), "node %d stake of primary %s", i, mid)
		}
		// The money: the client gets the whole fee back on the conviction and on the unwind, the judges' share
		// with it (protocol_cut.go::refundRetainedCut), the vindicated primary gets its held fee, and nobody else
		// moves.
		require.Equal(t, clientBefore.AddRaw(2000), balance(c, client), "node %d client", i)
		for j, miner := range actors[:20] {
			want := minerBefore[j]
			if miner.id == primary[sanctionSealedJobVindication] {
				want = want.AddRaw(int64(held[sanctionSealedJobVindication]))
			}
			require.Equal(t, want, balance(c, miner), "node %d miner %s", i, miner.id)
		}
		// Every jury is purged with its clock, its seals and its reveals (audit_round.go::clearSealedJuries), and
		// every retention with it.
		for _, id := range jobIDs {
			_, err := c.app.JobsKeeper.HeldFee.Get(c.headCtx(), id)
			require.Error(t, err, "node %d: the retention of %s is settled", i, id)
			_, err = c.app.JobsKeeper.HeldJudgeShare.Get(c.headCtx(), id)
			require.Error(t, err, "node %d: the judges' share of %s is settled", i, id)
			has, err := c.app.JobsKeeper.VerdictRounds.Has(c.headCtx(), id)
			require.NoError(t, err)
			require.False(t, has, "node %d: the clock of %s is purged", i, id)
			has, err = c.app.JobsKeeper.AuditCommittee.Has(c.headCtx(), id)
			require.NoError(t, err)
			require.False(t, has, "node %d: the seats of %s are released", i, id)
		}
	}
	// G90: the honest primary of the unwound audit is owed unwound_honest_pay_bps of its held part, and nobody
	// else is owed anything.
	require.Equal(t, map[string]uint64{primary[sanctionSealedJobUnwound]: g90}, r.dues())
	// The judges: one unit per judgement revealed, the abstention unpaid (judge_pay.go::noteJudgeSeat); the
	// vindicated job's share reaches the judges' fees, the refunded ones go back to the client.
	require.Equal(t, paidUnits, r.units(), "one seat unit per valid or invalid reveal")
	require.Equal(t, feesBefore+judgeShare, r.judgeFees(), "the vindicated job's share is the judges' fees")
	t.Logf("sealed juries replayed from height %d to %d: %d and %d replacements, G90 due %d",
		anchor, a.app.LastBlockHeight(), len(fresh[sanctionSealedJobVindication]), len(fresh[sanctionSealedJobUnwound]), g90)

	// The presence model of the table, the first epoch two blocks on: it pays the judges' seats by weight and
	// the G90 due, and no GPU presence, since the first window has no miner whose low-water mark started at
	// its opening (presence_source.go::GPUPresence). x/jobs arms the availability cadence the model asks for
	// (x/jobs/types/params_stake.go::CheckPresenceCadence); presence_prorata stays off, since it pays only the
	// availability challenges a miner proves, which this replay does not send.
	emissionBefore := sanctionAgree(t, nodes, "emission params", func(c *guardChain) emissiontypes.Params {
		ep, err := c.app.EmissionKeeper.Params.Get(c.headCtx())
		require.NoError(t, err)
		return ep
	})
	jobsBefore := p
	e1 := uint64(a.app.LastBlockHeight() + 2)
	require.Greater(t, e1, r.lastEpoch(), "premise: the first presence epoch is after the last epoch")
	ep := r.presenceParams(e1)
	require.True(t, ep.GPUPresencePaid(), "premise: the table pays GPU presence")
	p.AvailEpochBlocks = tab.number(t, "jobs.params.avail_epoch_blocks")
	p.AvailDeadlineBlocks = tab.number(t, "jobs.params.avail_deadline_blocks")
	require.NoError(t, jobstypes.CheckPresenceCadence(p, ep.EpochBlocks, ep.GPUPresencePaid()))
	r.setJobs(p)
	r.setEmission(ep)
	until(int64(e1) - 1)
	pp := *ep.Presence
	before := r.minerBalances()
	fees, factor := r.judgeFees(), r.factor()
	require.NotZero(t, fees, "premise: the epoch has judges' fees to pay")
	shares := r.units() // the presence mode: one share per unit (x/jobs/keeper/judge_pay.go::TakeJudgeSeats)
	require.NotEmpty(t, shares)
	judgePay := sanctionJudgePay(fees, factor, pp, shares)
	until(int64(e1))
	var paidJudges uint64
	for _, v := range judgePay {
		paidJudges += v
	}
	for i, c := range nodes {
		for _, miner := range actors[:20] {
			want := before[miner.id].AddRaw(int64(judgePay[miner.id]))
			if miner.id == primary[sanctionSealedJobUnwound] {
				want = want.AddRaw(int64(g90))
			}
			require.Equal(t, want, balance(c, miner), "node %d miner %s: its judge pay by presence and its G90 due", i, miner.id)
		}
		paid, err := c.app.EmissionKeeper.JudgePaidTotal.Get(c.headCtx())
		require.NoError(t, err, "node %d", i)
		require.Equal(t, paidJudges, paid, "node %d", i)
		unwoundPaid, err := c.app.EmissionKeeper.UnwoundPaidTotal.Get(c.headCtx())
		require.NoError(t, err, "node %d", i)
		require.Equal(t, g90, unwoundPaid, "node %d", i)
	}
	require.Equal(t, e1, r.lastEpoch())
	require.Empty(t, r.units(), "the epoch takes every seat unit")
	require.Empty(t, r.dues(), "the epoch pays every G90 due")
	require.Equal(t, fees-min(paidJudges, fees), r.judgeFees(), "the fees pay first, the Reserve the complement")
	require.Greater(t, len(judgePay), 1, "premise: several judges are paid")
	// The next epoch is set once its height is known; until then none falls due.
	ep.EpochBlocks = 1 << 30
	r.setEmission(ep)
	stakeAtE1 := map[string]uint64{}
	for _, miner := range actors[:20] {
		stakeAtE1[miner.id] = sanctionAgree(t, nodes, "stake of "+miner.id, func(c *guardChain) uint64 { return stake(c, miner.id) })
	}
	t.Logf("presence epoch %d paid %d judges %d udndr by presence from %d udndr of fees, and a G90 due of %d",
		e1, len(judgePay), paidJudges, fees, g90)

	worked := map[string]bool{} // the miners that commit or reveal after the first epoch
	redoPrimary, redoSeats, selectedSeats := sanctionRedoStage(r, p, worked)
	// The welcomes withdrawn so far, the sanction scenario's convictions included; the two of this stage are
	// among them (slash_miner.go::slashMiner calls stake.go::revokeWelcome on every conviction).
	revoked := r.welcomesRevoked()
	for _, mid := range []string{primary[sanctionSealedJobConviction], redoPrimary} {
		require.True(t, revoked[mid], "the convicted primary %s loses its welcome", mid)
	}
	sanctionOpenPhaseStage(r, p, ep, e1, stakeAtE1, worked, revoked, redoSeats, selectedSeats)

	r.setEmission(emissionBefore)
	r.setJobs(jobsBefore)
}

// sanctionRedoStage settles sanctionRedoCandidates jobs at the lowest audit rate, disputes the first one the
// lottery leaves unselected, and lets its sealed redo jury convict at the dispute's deadline, with no
// adjudication transaction: the path x/jobs/keeper/audit_round.go::concludeSealedRedo is the only one to
// (audit_sampling.go::resolveDisputedAudit). The jobs the lottery selects, sanctionRedoAudited always, are
// vindicated by their juries. It returns the disputed job's primary and the seats of the redo jury and of the
// selected juries, which all reveal.
func sanctionRedoStage(r *sealedReplay, p jobstypes.Params, worked map[string]bool) (string, []string, []string) {
	t, a, b, nodes, client := r.t, r.a, r.b, r.nodes, r.client
	low, full := p, p
	low.AuditSampleBps = sanctionRedoAuditSampleBps
	full.AuditSampleBps = 10000
	r.setJobs(low)
	ids := []string{sanctionRedoAudited}
	for i := 0; i < sanctionRedoCandidates; i++ {
		ids = append(ids, fmt.Sprintf("sealed-redo-%d", i))
	}
	var messages []sanctionMessage
	for _, id := range ids {
		messages = append(messages, sanctionMessage{client, &jobstypes.MsgOpenJob{Creator: client.address, JobId: id, Fee: 1000}})
	}
	r.block(t, a, b, messages...)
	r.block(t, a, b)
	primary := map[string]string{}
	messages = nil
	for _, id := range ids {
		primary[id] = sanctionAgree(t, nodes, "primary of "+id, func(c *guardChain) string {
			q, err := jobskeeper.NewQueryServerImpl(c.app.JobsKeeper).AssignedCommittee(c.headCtx(), &jobstypes.QueryAssignedCommitteeRequest{JobId: id})
			require.NoError(t, err)
			require.NotEmpty(t, q.Members)
			return q.Members[0]
		})
		miner := r.byID[primary[id]]
		messages = append(messages, sanctionMessage{miner, &jobstypes.MsgCreateCommit{Creator: miner.address, JobId: id + "__" + primary[id], ResultCommit: appEmbeddingHashOf("1,2,3"), AnswerHash: appTestAnswerHash}})
		worked[primary[id]] = true
	}
	r.block(t, a, b, messages...)
	// A settlement schedules its lottery for the next block (msg_server_settle_semantic.go::SettleSemantic),
	// which draws at the rate of that block.
	settle := func(id string) sanctionMessage {
		return sanctionMessage{client, &jobstypes.MsgSettleSemantic{Creator: client.address, JobId: id}}
	}
	r.block(t, a, b, settle(sanctionRedoAudited))
	r.setJobs(full)
	messages = nil
	for _, id := range ids[1:] {
		messages = append(messages, settle(id))
	}
	r.block(t, a, b, messages...)
	r.setJobs(low)
	r.block(t, a, b) // the candidates' lottery
	lottery := a.app.LastBlockHeight()
	r.setJobs(p)
	target := ""
	var selected []string
	for _, id := range ids {
		// A job the lottery selects gets its jury under its own id, and the selection marker is only kept for
		// an audit deferred for a jury under the floor (audit_sampling.go::runOptimisticAudit), which twenty
		// miners clear.
		sel := sanctionAgree(t, nodes, "jury of "+id, func(c *guardChain) bool {
			deferred, err := c.app.JobsKeeper.AuditSelected.Has(c.headCtx(), id)
			require.NoError(t, err)
			require.False(t, deferred, "premise: no audit of %s is deferred for a small jury", id)
			has, err := c.app.JobsKeeper.AuditCommittee.Has(c.headCtx(), id)
			require.NoError(t, err)
			return has
		})
		holding := sanctionAgree(t, nodes, "retention of "+id, func(c *guardChain) bool {
			_, ok := r.heldFee(c, id)
			return ok
		})
		if id == sanctionRedoAudited {
			require.True(t, sel, "premise: at 10000 bps the lottery selects %s", id)
		}
		if sel {
			selected = append(selected, id)
			require.True(t, holding, "a selected job keeps its retention for its jury")
			continue
		}
		require.False(t, holding, "an unselected job is released to its primary (antievasion.go::releaseHeld)")
		if target == "" {
			target = id
		}
	}
	require.NotEmpty(t, target, "premise: at %d bps the lottery leaves one of %d jobs unselected", sanctionRedoAuditSampleBps, sanctionRedoCandidates)
	victim := primary[target]

	// The dispute anchors a sealed redo jury at its height (redo_committee.go::anchorRedoCommittee); the selected
	// juries seal valid on every seat in the same block.
	audit, redo := jobstypes.JuryKind_JURY_KIND_AUDIT, jobstypes.JuryKind_JURY_KIND_REDO
	valid, invalid := jobstypes.VerdictVote_VERDICT_VOTE_VALID, jobstypes.VerdictVote_VERDICT_VOTE_INVALID
	selectedJuries := map[string][]string{}
	messages = []sanctionMessage{{client, &jobstypes.MsgDisputeVerdict{Creator: client.address, JobId: target}}}
	for _, id := range selected {
		selectedJuries[id] = r.jury(id)
		for _, mid := range selectedJuries[id] {
			messages = append(messages, r.seal(audit, id, mid, 1, valid))
		}
	}
	clientBefore := r.balance(a, client)
	stakeBefore := sanctionAgree(t, nodes, "stake of "+victim, func(c *guardChain) uint64 { return r.stake(c, victim) })
	r.block(t, a, b, messages...)
	disputed := a.app.LastBlockHeight()
	redoKey, ok := jobstypes.JuryKeyOf(target, redo)
	require.True(t, ok)
	redoSeats := r.jury(redoKey)
	redoRound := r.round(redoKey)
	require.Equal(t, disputed+int64(p.VerdictCommitBlocks), redoRound.CommitEnd, "the redo jury is sealed from the dispute")
	require.Equal(t, redoRound.CommitEnd+int64(p.VerdictRevealBlocks), redoRound.RevealEnd)
	bar := max((2*len(redoSeats)+2)/3, int(p.AuditMinQuorum))
	require.GreaterOrEqual(t, len(redoSeats), bar, "premise: the redo jury can reach its bar")
	require.NotContains(t, redoSeats, victim)
	for i, c := range nodes {
		require.Equal(t, clientBefore.SubRaw(int64(p.DisputeBond)), r.balance(c, client), "node %d: the bond is taken", i)
	}
	messages = nil
	for _, mid := range redoSeats {
		messages = append(messages, r.seal(redo, target, mid, 1, invalid))
	}
	r.block(t, a, b, messages...)

	// The reveals, each jury in its own reveal phase.
	reveals := map[int64][]sanctionMessage{}
	var heights []int64
	add := func(h int64, m sanctionMessage) {
		if _, seen := reveals[h]; !seen {
			heights = append(heights, h)
		}
		reveals[h] = append(reveals[h], m)
	}
	var selectedSeats []string
	for _, id := range selected {
		at := r.round(id).CommitEnd + 1
		for _, mid := range selectedJuries[id] {
			add(at, r.reveal(audit, id, mid, 1, valid))
			worked[mid] = true
			selectedSeats = append(selectedSeats, mid)
		}
	}
	for _, mid := range redoSeats {
		add(redoRound.CommitEnd+1, r.reveal(redo, target, mid, 1, invalid))
		worked[mid] = true
	}
	slices.Sort(heights)
	for _, h := range heights {
		r.until(h - 1)
		r.block(t, a, b, reveals[h]...)
	}

	// The deadline (msg_server_dispute.go::DisputeVerdict, audit_resolve_timeout after the dispute) waits for the
	// redo jury's last reveal and the dispute window, then concludes (resolveDisputedAudit).
	deadline := disputed + int64(p.AuditResolveTimeout)
	ready := max(redoRound.RevealEnd+1, disputed+int64(p.DisputeWindow))
	conclude := max(deadline, ready)
	r.until(conclude - 1)
	for i, c := range nodes {
		require.NotContains(t, r.job(c, target).State, "resolved", "node %d: the redo jury does not conclude before %d", i, conclude)
		if deadline < ready {
			has, err := c.app.JobsKeeper.PendingAuditResolve.Has(c.headCtx(), collections.Join(ready, target))
			require.NoError(t, err)
			require.True(t, has, "node %d: a deadline before the jury's last reveal moves to %d", i, ready)
		}
	}
	r.until(conclude)
	slash := stakeBefore * p.SlashLeakBps / 10000
	require.NotZero(t, slash)
	for i, c := range nodes {
		j := r.job(c, target)
		require.Contains(t, j.State, "+resolved+adjudicated", "node %d: concluded with no adjudication transaction (concludeSealedRedo)", i)
		require.Len(t, j.SlashRecords, 1, "node %d", i)
		require.Equal(t, victim, j.SlashRecords[0].MinerId, "node %d", i)
		require.Equal(t, slash, j.SlashRecords[0].Amount, "node %d", i)
		require.Equal(t, uint64(len(redoSeats)), j.AuditVoters, "node %d: every redo seat is tallied", i)
		require.Zero(t, j.DisputeBond, "node %d", i)
		require.Equal(t, stakeBefore-slash, r.stake(c, victim), "node %d", i)
		// The money: the fee back to the client out of the slash (slash_miner.go, refundFee), and the bond back
		// with an equal reward (msg_server_adjudicate.go::AdjudicateDispute).
		require.Equal(t, clientBefore.AddRaw(1000+int64(p.DisputeBond)), r.balance(c, client), "node %d client", i)
		revokedWelcome := false
		require.NoError(t, c.app.JobsKeeper.WelcomeRevoked.Walk(c.headCtx(), collections.NewPrefixedPairRange[string, string](victim),
			func(collections.Pair[string, string]) (bool, error) {
				revokedWelcome = true
				return true, nil
			}))
		require.True(t, revokedWelcome, "node %d: a conviction withdraws the welcome (slash_miner.go, cheat)", i)
		has, err := c.app.JobsKeeper.VerdictRounds.Has(c.headCtx(), redoKey)
		require.NoError(t, err)
		require.False(t, has, "node %d: the redo jury is purged", i)
		for _, id := range selected {
			require.Contains(t, r.job(c, id).State, "resolved+vindicated", "node %d: the selected %s is vindicated", i, id)
		}
	}
	units := map[string]uint64{}
	for _, mid := range redoSeats {
		units[mid]++
	}
	for _, mid := range selectedSeats {
		units[mid]++
	}
	require.Equal(t, units, r.units(), "one seat unit per judgement revealed in the redo and selected juries")
	t.Logf("redo jury of %d seats on %s (lottery at %d, %d selected) concluded at %d (deadline %d, ready %d): %d slashed",
		len(redoSeats), target, lottery, len(selected), conclude, deadline, ready, slash)
	return victim, redoSeats, selectedSeats
}

// sanctionOpenPhaseStage arms the open phase at sanctionOpenPhaseMinStake behind the registration cap, as the
// table sets them, lets half of the redo jurors take a place in the cap (a stake raised to min_stake and
// withdrawn under it, msg_server_stake.go::UnbondStake), and runs the second presence epoch: its GPU pay reads
// x/jobs/keeper/stake.go::welcomeWithheld for every miner that worked in the window
// (presence_source.go::GPUPresence).
func sanctionOpenPhaseStage(r *sealedReplay, p jobstypes.Params, ep emissiontypes.Params, e1 uint64, stakeAtE1 map[string]uint64,
	worked, revoked map[string]bool, redoSeats, selectedSeats []string) {
	t, a, b, nodes, tab := r.t, r.a, r.b, r.nodes, r.tab
	open := p
	open.MinStake = sanctionOpenPhaseMinStake
	// The table leaves the phase's dates to decide: it ends, and its ramp starts, far after the replay, so the
	// entry stake is the stake required all along (stake.go::requiredStake). The floors are bounded by
	// min_stake, as x/jobs/types/params_stake.go::validateEpoch16 requires.
	end := guardStart.Unix() + 1_000_000
	open.OpenPhase = &jobstypes.OpenPhaseParams{
		Enabled:                 tab.flag(t, "jobs.params.open_phase.enabled"),
		EntryStakeUdndr:         tab.number(t, "jobs.params.open_phase.entry_stake_udndr"),
		RampStartTime:           end,
		RampEndTime:             end,
		EndTime:                 end,
		HeldPayBps:              tab.number(t, "jobs.params.open_phase.held_pay_bps"),
		HeldPaySeconds:          tab.number(t, "jobs.params.open_phase.held_pay_seconds"),
		HeldPayToStake:          tab.flag(t, "jobs.params.open_phase.held_pay_to_stake"),
		PresenceFloorStakeUdndr: min(tab.number(t, "jobs.params.open_phase.presence_floor_stake_udndr"), open.MinStake),
		JuryMinStakeUdndr:       min(tab.number(t, "jobs.params.open_phase.jury_min_stake_udndr"), open.MinStake),
	}
	open.RegistrationCap = &jobstypes.RegistrationCapParams{
		Enabled:       tab.flag(t, "jobs.params.registration_cap.enabled"),
		WindowSeconds: tab.number(t, "jobs.params.registration_cap.window_seconds"),
		CapPerWindow:  tab.number(t, "jobs.params.registration_cap.cap_per_window"),
	}
	require.True(t, open.OpenPhase.Enabled && open.RegistrationCap.Enabled, "premise: the table opens the phase behind the cap")
	floor := open.OpenPhase.PresenceFloorStakeUdndr
	r.setJobs(open)

	// Half of the redo jurors, never a convicted miner, take a place in the cap.
	marked := map[string]bool{}
	var messages []sanctionMessage
	for i, mid := range redoSeats {
		if i%2 != 0 || revoked[mid] || marked[mid] {
			continue
		}
		own := sanctionAgree(t, nodes, "stake of "+mid, func(c *guardChain) uint64 { return r.stake(c, mid) })
		require.Less(t, own, open.MinStake)
		miner := r.byID[mid]
		up := open.MinStake - own
		messages = append(messages,
			sanctionMessage{miner, &jobstypes.MsgAddStake{Creator: miner.address, MinerId: mid, Amount: up}},
			sanctionMessage{miner, &jobstypes.MsgUnbondStake{Creator: miner.address, MinerId: mid, Amount: up}})
		marked[mid] = true
	}
	r.block(t, a, b, messages...)
	for i, c := range nodes {
		for _, miner := range r.actors[:20] {
			has, err := c.app.JobsKeeper.WelcomeAdmitted.Has(c.headCtx(), miner.id)
			require.NoError(t, err)
			require.Equal(t, marked[miner.id], has, "node %d miner %s: only a withdrawal under min_stake takes a place", i, miner.id)
		}
		w, err := c.app.JobsKeeper.RegistrationWindow.Get(c.headCtx())
		require.NoError(t, err, "node %d", i)
		require.Equal(t, uint64(len(marked)), w.Count, "node %d: one place per withdrawal", i)
	}

	// The second presence epoch two blocks on.
	e2 := uint64(a.app.LastBlockHeight() + 2)
	ep.EpochBlocks = e2
	require.NoError(t, jobstypes.CheckPresenceCadence(open, ep.EpochBlocks, ep.GPUPresencePaid()))
	r.setEmission(ep)
	r.until(int64(e2) - 1)
	pp := *ep.Presence
	before := r.minerBalances()
	fees, factor := r.judgeFees(), r.factor()
	judgePay := sanctionJudgePay(fees, factor, pp, r.units())
	// R272 (3), R273 a: during the phase, held_pay_bps of the seat pay of a judge below the judge's minimum
	// (min_stake here, stake.judge_min_stake_udndr being unset) is held in x/jobs (judge_pay.go::PayJudgeSeat,
	// stake.go::heldShareFor), the rest reaches its wallet.
	heldBps := open.OpenPhase.HeldPayBps
	require.NotZero(t, heldBps, "premise: the table holds part of a welcomed judge's seat pay")
	heldSeat, heldBefore := map[string]uint64{}, map[string]uint64{}
	for mid, amt := range judgePay {
		heldBefore[mid] = r.heldOf(mid)
		if sanctionAgree(t, nodes, "stake of "+mid, func(c *guardChain) uint64 { return r.stake(c, mid) }) < open.MinStake {
			heldSeat[mid] = amt * heldBps / 10000
		}
	}
	require.NotEmpty(t, heldSeat, "premise: a judge below the minimum is paid in the epoch")
	gpu := map[string]uint64{}
	classes := map[string]int{}
	for _, miner := range r.actors[:20] {
		mid := miner.id
		if !worked[mid] {
			continue
		}
		own := min(stakeAtE1[mid], sanctionAgree(t, nodes, "stake of "+mid, func(c *guardChain) uint64 { return r.stake(c, mid) }))
		counted := min(own, floor) // withheld: the smaller of the floor and the stake
		class := "withheld"
		switch {
		case own >= open.MinStake:
			class, counted = "staked", own
		case revoked[mid]:
			class = "revoked"
		case marked[mid]:
			class, counted = "welcomed", floor
		default:
			require.Less(t, own, floor, "premise: a withheld miner's stake is below the floor, so the two branches pay apart")
		}
		classes[class]++
		if counted > 0 {
			gpu[mid] = sanctionGPUPay(pp, factor, counted)
		}
	}
	require.NotZero(t, classes["welcomed"], "premise: a miner that took a place counts for the floor")
	require.NotZero(t, classes["withheld"], "premise: a miner that never took a place counts for its stake")
	require.NotZero(t, classes["revoked"], "premise: the convicted primary worked in the window")
	r.until(int64(e2))
	for i, c := range nodes {
		for _, miner := range r.actors[:20] {
			want := before[miner.id].AddRaw(int64(gpu[miner.id] + judgePay[miner.id] - heldSeat[miner.id]))
			require.Equal(t, want, r.balance(c, miner), "node %d miner %s: GPU presence %d and judge pay %d, %d of it held",
				i, miner.id, gpu[miner.id], judgePay[miner.id], heldSeat[miner.id])
		}
	}
	var heldTotal uint64
	for mid := range judgePay {
		require.Equal(t, heldBefore[mid]+heldSeat[mid], r.heldOf(mid), "judge %s: its held seat pay waits in x/jobs", mid)
		heldTotal += heldSeat[mid]
	}
	require.NotZero(t, heldTotal, "the epoch holds part of the seat pay")
	require.Equal(t, e2, r.lastEpoch())
	require.Empty(t, r.units())
	var gpuTotal, judgeTotal uint64
	for _, v := range gpu {
		gpuTotal += v
	}
	for _, v := range judgePay {
		judgeTotal += v
	}
	t.Logf("presence epoch %d after %d: GPU presence to %d miners, %d udndr, by class %v (floor %d); %d judges paid %d udndr, %d of it held, %d of them on selected seats",
		e2, e1, len(gpu), gpuTotal, classes, floor, len(judgePay), judgeTotal, heldTotal, len(selectedSeats))
}
