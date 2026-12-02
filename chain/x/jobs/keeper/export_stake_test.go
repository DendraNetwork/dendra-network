package keeper

import (
	"context"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Test hooks for the epoch-16 stake (stake.go, stake_queue.go, slash_miner.go). Compiled by go test
// only, like export_test.go.

// EnoughEligibleMinersToVerifyForTest exposes the OpenJob floor (pool_freeze.go), which the Nash guard
// now answers first when nobody in the pool could take the job.
func (k Keeper) EnoughEligibleMinersToVerifyForTest(ctx context.Context, jobId string, anchor uint64) error {
	return k.enoughEligibleMinersToVerify(ctx, jobId, anchor, jobModels{})
}

// ClearAuditCommitteeForTest exposes the purge of an audit's seats (miner_vitality.go).
func (k Keeper) ClearAuditCommitteeForTest(ctx context.Context, jobId string) {
	k.clearAuditCommittee(ctx, jobId)
}

// SeatWeightForTest exposes a juror's tally weight on an anchored committee (stake.go::seatWeight).
// The juror is the stored miner, at the given stake; an unknown id is a bare miner of that stake.
func (k Keeper) SeatWeightForTest(ctx context.Context, key, minerID string, stake uint64) uint64 {
	m, err := k.Miner.Get(ctx, minerID)
	if err != nil {
		m = types.Miner{MinerId: minerID}
	}
	m.Stake = stake
	return k.seatWeight(ctx, key, minerID, m)
}

// JurorWeightForTest exposes a stored juror's live tally weight (stake.go::jurorWeightOf).
func (k Keeper) JurorWeightForTest(ctx context.Context, key, minerID string) uint64 {
	m, err := k.Miner.Get(ctx, minerID)
	if err != nil {
		return 0
	}
	return k.jurorWeightOf(ctx, key, m)
}

// Required stakes and the judge's held share (stake.go), at a given time.
func JudgeRequiredStakeForTest(p types.Params, now int64) uint64 { return judgeRequiredStake(p, now) }
func RegistrationStakeForTest(p types.Params, now int64) uint64  { return registrationStake(p, now) }
func (k Keeper) JudgeHeldShareForTest(p types.Params, m types.Miner, pay uint64, now int64) uint64 {
	return k.judgeHeldShare(p, m, pay, now)
}

// MinerWeightForTest is a candidate and its weight, as the draws see it.
type MinerWeightForTest struct {
	ID    string
	Stake uint64
}

func toWeights(in []MinerWeightForTest) []minerWeight {
	out := make([]minerWeight, len(in))
	for i, m := range in {
		out[i] = minerWeight{id: m.ID, stake: m.Stake}
	}
	return out
}

// DrawWeightForTest exposes the weight of a miner in the work draw.
func (k Keeper) DrawWeightForTest(ctx context.Context, key string, m types.Miner, p types.Params) uint64 {
	return k.drawWeight(ctx, key, m, p, blockUnix(ctx))
}

// RestrictedMinerForTest exposes whether a miner is drawn under the newcomer rules (stake.go::restrictedMiner).
func (k Keeper) RestrictedMinerForTest(ctx context.Context, key string, m types.Miner, p types.Params) bool {
	restricted, _ := k.restrictedMiner(ctx, key, m, p, blockUnix(ctx))
	return restricted
}

// AppendJurorForTest exposes the jury hook both jury draws call.
func (k Keeper) AppendJurorForTest(ctx context.Context, cands []MinerWeightForTest, key string, m types.Miner) []MinerWeightForTest {
	got := k.appendJuror(ctx, toWeights(cands), key, m)
	out := make([]MinerWeightForTest, len(got))
	for i, w := range got {
		out[i] = MinerWeightForTest{ID: w.id, Stake: w.stake}
	}
	return out
}

// SelectWorkForTest runs the work draw's ordering (selectCommitteeOrdered) on weights.
func SelectWorkForTest(seed string, cands []MinerWeightForTest, size int) []string {
	return selectCommitteeOrdered(seed, toWeights(cands), size)
}

// DrawJuryForTest runs the audit jury's ordering on weights.
func DrawJuryForTest(seed, jobID string, cands []MinerWeightForTest, size int) []string {
	return drawAuditMembers(seed, jobID, toWeights(cands), size)
}

// JuryWeightOfForTest exposes the tally weight of a bare juror of that stake, outside the welcome.
func (k Keeper) JuryWeightOfForTest(ctx context.Context, stake uint64) uint64 {
	return k.jurorWeightOf(ctx, "", types.Miner{Stake: stake})
}

// NashMinStakeForTest exposes the per-miner deterrence guard.
func NashMinStakeForTest(fee uint64, p types.Params) uint64 { return nashMinStake(fee, p) }

// CoversJobForTest exposes whether a miner holding no open job may be drawn for a fee.
func (k Keeper) CoversJobForTest(ctx context.Context, key string, m types.Miner, p types.Params, fee uint64) bool {
	return k.coversJob(ctx, key, m, p, 0, fee, blockUnix(ctx))
}

// NashCoveredForTest exposes OpenJob's deterrence guard: whether a miner the draw could take covers this fee
// over its open jobs.
func (k Keeper) NashCoveredForTest(ctx context.Context, p types.Params, fee uint64) bool {
	return k.nashCovered(ctx, p, fee, jobModels{})
}

// NashCoveredOnModelsForTest is NashCoveredForTest for a job on `model`, judged by `judge` and compared
// through `embed` (an enforced registry).
func (k Keeper) NashCoveredOnModelsForTest(ctx context.Context, p types.Params, fee uint64, model, judge, embed string) bool {
	return k.nashCovered(ctx, p, fee, jobModels{model: model, judge: judge, embed: embed})
}

// WindowChallengesForTest exposes the challenges rolled in a presence window (presence_source.go).
func WindowChallengesForTest(from, to, eb uint64) uint64 { return windowChallenges(from, to, eb) }

// RequiredStakeForTest exposes the required stake at a block time.
func RequiredStakeForTest(p types.Params, now int64) uint64 { return requiredStake(p, now) }

// NewcomerAuditBpsForTest exposes the newcomer audit hook.
func (k Keeper) NewcomerAuditBpsForTest(ctx context.Context, minerID string) uint64 {
	return k.newcomerAuditBps(ctx, minerID)
}

// HeldPayShareForTest exposes the open phase's held pay hook.
func (k Keeper) HeldPayShareForTest(p types.Params, m types.Miner, pay uint64, now int64) uint64 {
	return k.heldPayShare(p, m, pay, now)
}

// SlashForTest runs slashMiner with a bps policy, as the job sites do (fault at the job's freeze
// height), or with an explicit fault height when job is nil and faultKnown is set.
func (k Keeper) SlashForTest(ctx context.Context, m *types.Miner, bps uint64, job *types.Job, faultHeight int64, faultKnown bool) error {
	return k.slashMiner(ctx, m, minerSlash{bps: bps, key: m.MinerId, job: job, faultHeight: faultHeight, faultKnown: faultKnown})
}

// MatureUnbondingForTest runs the queue's end-block step.
func (k Keeper) MatureUnbondingForTest(ctx context.Context) error { return k.matureUnbonding(ctx) }

// PurgeExpiredCardsForTest runs the attestations' end-block step.
func (k Keeper) PurgeExpiredCardsForTest(ctx context.Context, now int64) error {
	return k.purgeExpiredCards(ctx, now)
}

// CardAllowsForTest exposes what each card reader asks.
func (k Keeper) CardAllowsForTest(ctx context.Context, address string, required bool) bool {
	return k.cardAllows(ctx, address, required, blockUnix(ctx))
}

// ModuleStakeHoldingsForTest is every stake plus the queue.
func (k Keeper) ModuleStakeHoldingsForTest(ctx context.Context) (uint64, error) {
	return k.moduleStakeHoldings(ctx)
}

// MinerUnbondingForTest lists a miner's queue entries.
func (k Keeper) MinerUnbondingForTest(ctx context.Context, minerID string) ([]types.UnbondingEntry, error) {
	return k.minerUnbonding(ctx, minerID)
}

// QueueHeldPayForTest queues a held part as payMinerShare does (held_pay.go::queueHeldPay).
func (k Keeper) QueueHeldPayForTest(ctx context.Context, minerID, recipient string, amt uint64, o types.OpenPhaseParams, jobID string) error {
	return k.queueHeldPay(ctx, minerID, recipient, amt, o, jobID)
}

// PutUnbondingForTest writes a queue entry and its two indexes as given, joining it to nothing.
func (k Keeper) PutUnbondingForTest(ctx context.Context, e types.UnbondingEntry) error {
	return k.putUnbonding(ctx, e)
}

// CreditStakeForTest exposes the restitution credit.
func (k Keeper) CreditStakeForTest(ctx context.Context, m *types.Miner, amt uint64) error {
	return k.creditStake(ctx, m.MinerId, m, amt)
}

// AuditVerdictTallyForTest exposes the audit jury tally (antievasion.go).
func (k Keeper) AuditVerdictTallyForTest(ctx context.Context, jobID, primID string) (cheated, valid bool) {
	cheated, valid, _, _, _, _, _ = k.auditVerdictTally(ctx, jobID, primID)
	return cheated, valid
}
