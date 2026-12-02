package keeper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Anchored audit committee.
//
// A verdict tally that authenticates the voting set only by "is a registered miner" is open to sybils:
// `CreateMiner` is permissionless and the bond is refunded on exit, so four identities at `min_stake`
// (0.2 DNDR) would be enough to slash 80 % of an honest miner's stake for the price of gas. The
// anti-false-slash guard, the N=5 veto, would become the vector of the false slash.
//
// An action that costs nothing and risks nothing is not a security primitive. The anchor leaves the
// decision rule alone and authenticates the voting set: voting requires having been drawn, and the
// draw is weighted by stake. An attack by multiplying identities becomes an attack by capital,
// correctly priced.

// auditCommitteeDomain separates the audit-committee draw from `auditDomain` (the yes/no draw deciding
// whether a job is audited) and from the assignment seed: two draws over the same block seed must
// never be correlated.
const auditCommitteeDomain = "dendra/audit-committee/v1|"

// auditCommitteeDrawSize is the number of juror members drawn and anchored per audited job.
//
// Deliberate oversampling: drawing exactly `audit_min_quorum` members would make the
// quorum unreachable in practice, because only miners actually running a judge answer. Until epoch
// 14 nothing on chain distinguished them, which is why the draw was made wide (15) while the quorum
// stayed unchanged: the anti-sybil bound holds (one must be drawn, and the draw is stake-weighted)
// while participation becomes reachable again.
//
// The governed draw size now exists, `audit_committee_draw_size`,
// read through `effectiveAuditDrawSize` (policy_params.go). This constant is its compiled default,
// selected at 0. The security property does not depend on this value being governable; only
// liveness does.
//
// Since epoch 15 the candidates are the declared judges that answer (judge.go),
// and the jury is the smaller of this size and their number, which is what `drawAuditMembers`
// already does with fewer candidates than seats. The size and its default stay what they are; what
// changed is who can fill a seat.
const auditCommitteeDrawSize = 15

// drawAuditMembers is the pure core of the draw (testable without a keeper), deterministic and free of
// floating point.
//
// It reuses the scoring of `selectCommittee`: score = H(seed|id) / stake, compared by integer cross
// product, hence identical on every validator. The `k` smallest scores are kept: the larger the stake,
// the smaller the score, and the more often the miner is drawn. An identity holds one seat at most:
// split across N identities, a small share of the eligible stake gains few seats, a large one about
// k x share, and at or below the draw size every eligible miner is seated (N identities, N seats).
//
// It returns a sorted list (score order): the anchor must be reproducible byte for byte, otherwise two
// validators would write different strings for the same draw and the chain would fork.
func drawAuditMembers(seed, jobId string, cands []minerWeight, k int) []string {
	return drawMembersWithDomain(auditCommitteeDomain, seed, jobId, cands, k)
}

// drawMembersWithDomain is the same draw with a parameterised domain, used for the
// re-adjudication committee: two committees drawn for the same job over the same seed must be
// decorrelated, otherwise knowing one gives the other. The domain is the only separator.
func drawMembersWithDomain(domain, seed, jobId string, cands []minerWeight, k int) []string {
	if k <= 0 || len(cands) == 0 {
		return nil
	}
	h := sha256.Sum256([]byte(domain + seed + "|" + jobId))
	drawSeed := hex.EncodeToString(h[:])

	// selectCommittee returns a set (map order, non-deterministic on iteration) and an ordered list is
	// needed here, so the same sort is replayed and then truncated.
	type scored struct {
		id    string
		h     [32]byte
		stake uint64
	}
	all := make([]scored, 0, len(cands))
	for _, m := range cands {
		all = append(all, scored{id: m.id, h: sha256.Sum256([]byte(drawSeed + "|" + m.id)), stake: m.stake})
	}
	sort.Slice(all, func(i, j int) bool {
		return lessByStakeScore(all[i].h, all[i].stake, all[i].id, all[j].h, all[j].stake, all[j].id)
	})

	if k > len(all) {
		k = len(all) // fewer eligible miners than seats: take everyone
	}
	out := make([]string, 0, k)
	for i := 0; i < k; i++ {
		out = append(out, all[i].id)
	}
	return out
}

// drawAuditCommittee draws and returns the members entitled to judge `jobId`: the jury the lottery draws
// from its memo of pools (audit_sampling.go::runOptimisticAudit), written once here as the reference.
// Eligible: every registered miner except the primary (it does not judge itself) and except the
// disputer when the disputer is itself a miner (it does not judge its own accusation).
func (k Keeper) drawAuditCommittee(ctx context.Context, seed, jobId, primaryId, disputerId string) ([]string, error) {
	cands, size, err := k.auditJudgeCandidates(ctx, jobId, primaryId, disputerId)
	if err != nil {
		return nil, err
	}
	return drawAuditMembers(seed, jobId, cands, size), nil
}

// auditJudgeCandidates is the candidate set of an audit jury and the number of seats to fill: the
// miners of the job's pool (auditJuryPool) less the parties of the job (juryExclusions), in the order
// of the miner walk. Epoch 16: the replacement round of a sealed jury draws from the same set
// (audit_round.go::closeCommitPhase), so a replacement seat passes every filter a first seat passes;
// there is one predicate, not two. G125: the lottery draws from the same pool through its memo
// (juryPools), filtered the same way.
func (k Keeper) auditJudgeCandidates(ctx context.Context, jobId, primaryId, disputerId string) ([]minerWeight, int, error) {
	// Frozen pool. The vitality guard below does not close this hole, on purpose:
	// `eligibleAsJuror` explicitly admits a brand-new miner, because vitality must never become an
	// entry filter (miner_vitality.go), otherwise a fresh node that has never judged would be
	// ineligible forever. The freeze therefore works on a different dimension: the registration
	// height compared against the job's anchor, never activity. See pool_freeze.go.
	freeze, fErr := k.jobPoolFreezeHeight(ctx, jobId)
	if fErr != nil {
		return nil, 0, fErr
	}
	// The job's models: a juror judges with the job's judge model and compares through its embedder, so
	// it must have listed both at the pool anchor (`job_models.go::servesAudit`).
	jm, jmErr := k.jobModelsFor(ctx, jobId)
	if jmErr != nil {
		return nil, 0, jmErr
	}
	pool := k.auditJuryPool(ctx, jobId, freeze, jm)
	if pool.err != nil {
		return nil, 0, pool.err
	}
	exIDs, exOps := k.juryExclusions(ctx, jobId, primaryId, disputerId)
	return pool.partyFiltered(exIDs, exOps), pool.size, nil
}

// juryCandidate is a miner that passes every filter of an audit jury but the exclusion of the job's
// parties (juryExclusions), with what that exclusion and the draw read of it: its operator, its payee
// (payee.go::PayeeOf) and its capped jury weight (appendJuror).
type juryCandidate struct {
	id, operator, payee string
	weight              uint64
}

// juryPool is the candidate set of the audit juries of every job frozen at one pool anchor on one judge and
// embedder, before the parties' exclusions, in the order of the miner walk, with the seats to fill, or the
// error of the walk.
type juryPool struct {
	base []juryCandidate
	size int
	err  error
}

// eligibleBesides is the number of candidates of the pool other than minerID: the count the high audit rate
// is gated on (audit_sampling.go::auditRate), which no party of the job can lower.
func (pl *juryPool) eligibleBesides(minerID string) int {
	n := len(pl.base)
	for _, c := range pl.base {
		if c.id == minerID {
			return n - 1
		}
	}
	return n
}

// partyFiltered is the pool without the parties juryExclusions names for one job, in walk order, at their
// jury weights: the candidate set auditJudgeCandidates returns for that job.
func (pl *juryPool) partyFiltered(exIDs, exOps map[string]bool) []minerWeight {
	var cands []minerWeight
	for _, c := range pl.base {
		if !excludedParty(exIDs, exOps, c.id, c.operator, c.payee) {
			cands = append(cands, minerWeight{id: c.id, stake: c.weight})
		}
	}
	return cands
}

// juryPoolKey is what the pool of a job depends on within a block: its pool anchor, and the judge and the
// embedder a juror must serve. The embedder counts only with a judge (job_models.go::servesAudit).
type juryPoolKey struct {
	freeze       uint64
	judge, embed string
}

// juryPools memoises the pools of one call of runOptimisticAudit, in memory only and never written: the
// miners are walked once per pool and block, not once per job. walks counts the walks.
type juryPools struct {
	byKey map[juryPoolKey]*juryPool
	walks int
}

func newJuryPools() *juryPools { return &juryPools{byKey: map[juryPoolKey]*juryPool{}} }

// forget drops every pool, after a step of the lottery that can change who may sit: an unwind bills the
// unanswered seats of the jury it closes (audit_jury_floor.go::deferAuditForSmallJury), and the judge
// filter reads that count (judge.go::eligibleAsJudgeAt). Nothing else the lottery writes is read by a
// jury filter.
func (pools *juryPools) forget() { clear(pools.byKey) }

// juryPoolOf is the pool of jobId, job being its stored record, from the memo or walked once into it. A pool
// anchor that cannot be read is the job's own error, never memoised. A walk that fails is memoised with its error:
// the later jobs of the same key in the same call get that error without a walk. It comes from the state, the same
// on every node, and a second walk would return it again, so the outcome is the same and only the log lines differ
// (the seed outage's bound defers each such job, audit_unwind.go::unwindSeedOutage).
func (k Keeper) juryPoolOf(ctx context.Context, jobId string, job types.Job, pools *juryPools) *juryPool {
	freeze, err := k.jobPoolFreezeHeight(ctx, jobId)
	if err != nil {
		return &juryPool{err: err}
	}
	jm := jobModelsOf(job)
	key := juryPoolKey{freeze: freeze, judge: jm.judge, embed: jm.embed}
	if key.judge == "" {
		key.embed = ""
	}
	if pool, ok := pools.byKey[key]; ok {
		return pool
	}
	pool := k.auditJuryPool(ctx, jobId, freeze, jm)
	pools.byKey[key], pools.walks = pool, pools.walks+1
	return pool
}

// auditJuryPool walks the miners for the pool of the audit juries frozen at freeze on the models jm, the
// filters below in the order they refuse. jobId names the job the walk is for in a log line, and nothing else.
func (k Keeper) auditJuryPool(ctx context.Context, jobId string, freeze uint64, jm jobModels) *juryPool {
	h := uint64(sdk.UnwrapSDKContext(ctx).BlockHeight())
	// Params are read once, before the walk. `eligibleAsJuror` reads them itself, so leaving it inside
	// the loop meant one store read per registered miner, and this draw runs once per job settled in
	// the block, in an EndBlocker with no gas. The window is the only thing the predicate needs from
	// them. Unreadable params keep the compiled constant, as the predicate does on its own.
	window := jurorFreshnessBlocks
	prm, prmErr := k.Params.Get(ctx)
	if prmErr == nil {
		window = effectiveJurorFreshness(prm)
	}
	jf := judgeFilterOf(prm, prmErr == nil)
	var base []juryCandidate
	err := k.Miner.Walk(ctx, nil, func(key string, m types.Miner) (bool, error) {
		if !k.minerInFrozenPool(ctx, jobId, key, freeze) {
			return false, nil
		}
		if !jm.servesAudit(m, freeze) {
			return false, nil
		}
		if !k.eligibleAsJurorInWindow(ctx, key, h, window) {
			return false, nil
		}
		// A juror whose machine is off holds a seat and never votes, so the draw now asks
		// whether it answered the current or the previous availability challenge. Unreadable params leave
		// presence unmeasured, as they leave the window at its compiled value.
		if prmErr == nil && !k.minerPresentAt(ctx, key, h, prm) {
			return false, nil
		}
		// Epoch 15: a seat belongs to a declared judge that answers. The three filters above
		// are unchanged and this one is added after them; it reads the same params, already in hand.
		if !k.eligibleAsJudgeAt(ctx, key, h, jf) {
			return false, nil
		}
		// Card rule, jury floor, capped weight (stake.go).
		if w := k.appendJuror(ctx, nil, key, m); len(w) == 1 {
			base = append(base, juryCandidate{id: key, operator: m.Operator, payee: PayeeOf(m), weight: w[0].stake})
		}
		return false, nil
	})
	if err != nil {
		return &juryPool{err: err}
	}
	size := auditCommitteeDrawSize
	if prmErr == nil {
		size = effectiveAuditDrawSize(prm) // governed, 0 selecting the compiled 15
	}
	// Safety net: a committee smaller than the quorum would make the slash mathematically inert, and
	// no configuration may produce a guard that can never fire.
	if prmErr == nil && prm.AuditMinQuorum > asUint64(size) {
		size = int(prm.AuditMinQuorum)
	}
	return &juryPool{base: base, size: size}
}

// juryExclusions is who no jury of job jobId may seat, by identity and by operator (epoch 16, G27).
//
// The draws used to exclude the primary and the disputer by miner id only, and the disputer is an
// address: `anchorRedoCommittee` compared every miner id with `msg.Creator`, which never matched, so a
// disputer's own miner could sit on the jury of its own accusation. And a primary's operator could hold
// a second identity on the jury that judges it. Both are closed here, once for both draws: the
// primary's addresses, the disputer as an operator, and the miner id the disputer's address
// derives (types/miner_id.go::DeriveMinerID). A candidate is excluded by its operator and by its payee
// (`excludedFromJury`). An empty operator is never an exclusion, so a miner whose
// operator was never set does not exclude every other such miner.
//
// The primary's addresses are the two it proves it holds: its creator, the address its id
// derives from, and the operator that signed its commit on the job, which the commit handler requires to be
// its operator at that moment (msg_server_commit.go::CreateCommit). Its operator and payout address as they
// stand are labels its creator writes with MsgUpdateMiner, for free, at any time and without any signature of
// the address named: read as exclusions, they let a primary name the operator of honest jurors between its
// commit and its lottery and take them off its own jury, which then held only its own jurors. These exclusions
// keep a farm's conflict of interest off its own juries; they are no defence against sybils, since a cheater
// gives its jurors keys of their own, which no label reveals (the stake-weighted draw is that defence). A
// candidate that names one of the primary's two addresses as its operator or its payee stays off; a primary that
// shares only a payout address with jurors, or rotates its operator after its commit, no longer keeps them off.
// A commit that cannot be read excludes nobody, as a primary record that cannot be read does. The disputer's
// address is proven by its own signature.
func (k Keeper) juryExclusions(ctx context.Context, jobId, primaryId, disputer string) (ids, ops map[string]bool) {
	ids, ops = map[string]bool{}, map[string]bool{}
	if primaryId != "" {
		ids[primaryId] = true
		if m, err := k.Miner.Get(ctx, primaryId); err == nil && m.Creator != "" {
			ops[m.Creator] = true
		}
		if c, err := k.Commit.Get(ctx, jobId+"__"+primaryId); err == nil && c.Creator != "" {
			ops[c.Creator] = true
		}
	}
	if disputer != "" {
		ids[disputer] = true
		ops[disputer] = true
		if bz, err := k.addressCodec.StringToBytes(disputer); err == nil {
			if id, dErr := types.DeriveMinerID(bz); dErr == nil {
				ids[id] = true
			}
		}
	}
	return ids, ops
}

// excludedFromJury says whether a candidate is a party to the jury it would sit on: its id is excluded,
// or its operator or its payee is one of the excluded addresses (`juryExclusions`). The payee is the
// address a miner is paid at (payee.go::PayeeOf): a miner paid at the primary's operator works for it.
// An empty address excludes nobody.
func excludedFromJury(ids, ops map[string]bool, id string, m types.Miner) bool {
	return excludedParty(ids, ops, id, m.Operator, PayeeOf(m))
}

// excludedParty is excludedFromJury on a candidate's id, operator and payee.
func excludedParty(ids, ops map[string]bool, id, operator, payee string) bool {
	if ids[id] {
		return true
	}
	if operator != "" && ops[operator] {
		return true
	}
	return payee != "" && ops[payee]
}

// asUint64 is a comparison adapter (AuditMinQuorum is a uint64, the draw size is an int).
func asUint64(n int) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// auditCommitteeAllowed reads the anchored list and returns it as a set.
// `ok=false` means "no anchor", and the caller must then fail closed (no hard slash). The asymmetry is
// deliberate: missing a cheater is bounded and stays negative-expected-value for the cheater,
// whereas slashing an honest miner is catastrophic and irreversible in reputation.
func (k Keeper) auditCommitteeAllowed(ctx context.Context, jobId string) (map[string]bool, bool) {
	raw, err := k.AuditCommittee.Get(ctx, jobId)
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, false
	}
	allowed := make(map[string]bool, 8)
	for _, id := range strings.Split(raw, ",") {
		if id = strings.TrimSpace(id); id != "" {
			allowed[id] = true
		}
	}
	if len(allowed) == 0 {
		return nil, false
	}
	return allowed, true
}
