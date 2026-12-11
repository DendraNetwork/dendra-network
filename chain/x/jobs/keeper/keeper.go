package keeper

import (
	"fmt"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/address"
	corestore "cosmossdk.io/core/store"
	"github.com/cosmos/cosmos-sdk/codec"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

type Keeper struct {
	storeService corestore.KVStoreService
	cdc          codec.Codec
	addressCodec address.Codec
	// Address capable of executing a MsgUpdateParams message.
	// Typically, this should be the x/gov module account.
	authority []byte

	Schema collections.Schema
	Params collections.Item[types.Params]

	bankKeeper          types.BankKeeper
	emissionKeeper      types.EmissionKeeper
	modelRegistryKeeper types.ModelRegistryKeeper
	Miner               collections.Map[string, types.Miner]
	// Job is indexed (G99): every write keeps LiveJob equal to the jobs a consensus walk can still need
	// (job_live.go::jobIsLive), so those walks read the jobs in flight, never the whole history.
	Job     *collections.IndexedMap[string, types.Job, jobIndexes]
	LiveJob collections.KeySet[string]
	// G18 (job_prune.go): the finished jobs by finish height, oldest first, and the same height by job id,
	// both written by the Job collection on every write; and the ids the deletion pass deleted, which
	// OpenJob never opens again.
	JobFinished     collections.KeySet[collections.Pair[int64, string]]
	JobFinishHeight collections.Map[string, int64]
	JobTombstone    collections.KeySet[string]
	Pools           collections.Item[types.Pools]
	Commit          collections.Map[string, types.Commit]
	Beacon          collections.Map[string, types.Beacon]
	// PendingReveal indexes the jobs awaiting committee reveal (deferred reveal).
	// Key = (revealHeight, jobId); the EndBlocker freezes the beacon seed at revealHeight.
	PendingReveal collections.KeySet[collections.Pair[int64, string]]
	// Availability: current challenge (rolled every epoch) plus the presences proven per epoch.
	AvailChallenge collections.Item[string]
	// AvailChallengeHeight is the height whose EndBlock rolled AvailChallenge (availChallengeEpoch).
	AvailChallengeHeight collections.Item[int64]
	Available            collections.KeySet[collections.Pair[int64, string]]
	// VRF public key per validator (bech32 operator account -> vrf_pubkey hex). Consulted by the
	// ABCI++ vote-extension handlers; dormant while vote extensions are off.
	ValidatorVrfPubkey collections.Map[string, string]
	// Anchored audit committee (jobId -> IDs joined by ','). Written at sampling time by
	// runOptimisticAudit; only its members count in auditVerdictTally. Without this anchor the tally
	// authenticated voters merely as "registered miner", so 4 identities at min_stake could slash 80%
	// of an honest miner's stake.
	AuditCommittee collections.Map[string, string]

	// WorkCommittee is the work committee, anchored as soon as it is derivable. It is a
	// store separate from AuditCommittee, because three consumers read every entry of that one as a jury seat.
	WorkCommittee collections.Map[string, string]
	// Decentralized seed aggregated from the VRF vote extensions, per block height.
	DecentralizedSeed collections.Map[int64, []byte]
	// Number of contributors to the decentralized seed per height, feeding the
	// committee_min_vrf_contributors floor: an under-decentralized seed raises an alert and falls back
	// instead of degrading silently.
	DecentralizedSeedContributors collections.Map[int64, uint64]
	// Block hash per height (written by the PreBlocker when vote extensions are active).
	BlockHash collections.Map[int64, []byte]
	// Optimistically settled jobs awaiting the audit draw. Key = (auditHeight, jobId).
	// The EndBlocker draws H(seed || jobId) mod 10000 < audit_sample_bps, and the job becomes +disputed if audited.
	// Dormant in verification mode 0.
	PendingAudit collections.KeySet[collections.Pair[int64, string]]

	// PendingJobExpiry indexes the jobs whose client escrow returns if nobody serves them (see keys.go).
	PendingJobExpiry collections.KeySet[collections.Pair[int64, string]]
	// Count of optimistic jobs served per miner (anti-Sybil probation; key = minerId).
	MinerOptimisticCount collections.Map[string, uint64]
	// Jobs whose audit draw is already won but whose opening is deferred (jury too small).
	// It keeps a retry from replaying the auditDraw lottery and releasing the payment unverified.
	AuditSelected collections.KeySet[string]
	// Jobs whose held-fee release failed on send and remains due (replayed by the EndBlocker).
	PendingHeldRelease collections.KeySet[string]
	// Monotonic count of opened audits, an independent source for the partition test; without it,
	// "sum of the classes == opened" would be a tautology. One increment per job.
	AuditsOpened collections.Item[uint64]
	// Creation height of each held fee (strict twin of HeldFee), which feeds held_oldest_age. Under
	// deferral, "held is not lost" is only falsifiable through this date.
	HeldSince collections.Map[string, uint64]
	// Anchoring height of each seated committee (twin of AuditCommittee, keys jobId and __redo), which
	// feeds oldest_lock_age_blocks. "Locked is not seized" is only falsifiable through this date.
	CommitteeSince collections.Map[string, uint64]
	// Height of the last anchored commit, per miner: the on-chain proof of vitality.
	// It feeds (a) audit-jury eligibility and (b) the eviction of inactive miners.
	// Absent means "seen recently" (benign default: not exported at genesis, see keys.go).
	MinerLastCommitHeight collections.Map[string, uint64]
	// Registration height. Without it, "never committed" and "brand new" were the same signal
	// (a missing entry) and the vitality guard missed its target.
	MinerRegisteredHeight collections.Map[string, uint64]
	// Pool freeze height of each job, written at `OpenJob`. It is the twin of
	// `MinerRegisteredHeight`: the two are compared (`registered <= freeze`), so they are written and
	// re-armed by the same code at the same height (§3.b). Absent is an error, neither permissive (which
	// would reopen identifier grinding) nor restrictive (which would empty the committee silently).
	JobPoolFreezeHeight collections.Map[string, uint64]
	// G16: the answer anchor of each job, the last block before the first one in which a member of its work
	// committee can commit (CreateCommit refuses before the reveal and in the reveal block itself), written
	// once by the path that lands the committee seed (work_committee.go::recordAnswerAnchor). The early
	// declaration counts its window from the block after it; absent, the job cannot be declared.
	JobAnswerAnchor collections.Map[string, uint64]
	// G16: the declarations accepted and not judged yet, by job id. The EndBlocker of the block judges them
	// after every transaction of the block (job_expiry.go::judgeDeclarations).
	PendingDeclaration collections.KeySet[string]
	// Open audits awaiting self-resolution by timeout. Key = (deadlineHeight, jobId).
	PendingAuditResolve collections.KeySet[collections.Pair[int64, string]]
	// Second, appeal deadline (late reveal). Key = (appealDeadlineHeight, jobId). Dormant if appeal_window==0.
	PendingAppealResolve collections.KeySet[collections.Pair[int64, string]]
	// Held fee (windowed hold) per jobId, awaiting audit finality (released to the primary when
	// vindicated or not audited; refunded to the client on clawback). Dormant if hold_bps==0.
	HeldFee collections.Map[string, uint64]
	// Deferred burn held per jobId (burned at finality, returned to the client on clawback).
	// Dormant if hold_bps==0.
	HeldBurn collections.Map[string, uint64]
	// Slashable liveness, sliding window: per miner, a 64-bit bitmask of the absences over the last
	// epochs (bit0 = most recent) plus the last epoch processed. Dormant while avail_slash_bps==0.
	AvailFailCount       collections.Map[string, uint64]
	AvailFailWindowStart collections.Map[string, uint64]
	// Share of voting power (bps) held by the valid VRF contributors to the decentralized seed, per
	// height (written by the PreBlocker along with the seed). It feeds the dynamic ⌈2N/3⌉ floor in power
	// (anti dust-Sybil) of committeeBaseSeed. Absent means static floor only (dormant).
	DecentralizedSeedContributorPower collections.Map[int64, uint64]
	// The protocol cut of each optimistic job, share by share, retained until finality.
	HeldValidatorShare collections.Map[string, uint64]
	HeldTeamShare      collections.Map[string, uint64]
	HeldTreasuryShare  collections.Map[string, uint64]
	// The Demand a job credits its miner at finality (absent when client == operator).
	HeldDemand collections.Map[string, uint64]
	// Last availability epoch each miner proved. Absent = never proved.
	MinerLastPresentEpoch collections.Map[string, uint64]
	// Epoch 15: the judge state (types/keys.go). MinerJudge is the jury pool; the three dates and
	// counts decide whether a declared judge is a candidate at a draw height (judge.go).
	MinerJudge               collections.KeySet[string]
	MinerJudgeDeclaredHeight collections.Map[string, uint64]
	MinerLastVerdictHeight   collections.Map[string, uint64]
	MinerMissedDraws         collections.Map[string, uint64]
	// Epoch 16: sealed verdicts, keyed by (jury key, miner id), and the phase clock of each sealed
	// jury (types/keys.go, keeper/audit_round.go).
	VerdictSeals   collections.Map[collections.Pair[string, string], types.VerdictSeal]
	VerdictReveals collections.Map[collections.Pair[string, string], types.VerdictReveal]
	VerdictRounds  collections.Map[string, types.VerdictRound]
	// The end of each sealed jury's commit phase, keyed by (height, jury key).
	PendingVerdictPhase collections.KeySet[collections.Pair[int64, string]]
	// The height from which the judge rules apply (judge_rules.go); absent, they are off.
	JudgeRulesHeight collections.Item[int64]
	// Epoch 16, the judges' pay (types/keys.go, keeper/judge_pay.go).
	HeldJudgeShare     collections.Map[string, uint64]
	JudgeSeatUnits     collections.Map[string, uint64]
	JudgeWeights       collections.Map[collections.Pair[uint64, string], uint64]
	JudgeWeightsPeriod collections.Item[uint64]
	JudgeTrapRoots     collections.Map[uint64, string]
	// G90: what honest primaries of unwound audits are owed, per miner, until an emission epoch reads it.
	UnwoundHonestDue collections.Map[string, uint64]
	// The fee-free work quota (free_work.go): per miner and per block, at the height of the last use.
	FreeUse      collections.Map[string, types.FreeUse]
	FreeUseBlock collections.Item[types.FreeUse]
	// Epoch 16, the stake (types/keys.go). The unbonding queue is keyed by a sequence and indexed by
	// completion time (the end blocker pays what is due) and by miner (a slash reaches its entries); its held
	// entries alone are indexed by (miner, completion time, sequence), which held_pay.go reads without the
	// withdrawals and exits of the miner (G120).
	UnbondingQueue       collections.Map[uint64, types.UnbondingEntry]
	UnbondingByTime      collections.KeySet[collections.Pair[int64, uint64]]
	UnbondingByMiner     collections.KeySet[collections.Pair[string, uint64]]
	UnbondingSeq         collections.Sequence
	UnbondingHeld        collections.KeySet[collections.Triple[string, int64, uint64]]
	StakeLow             collections.Map[string, types.StakeLow]
	AddressCard          collections.Map[string, types.AddressCard]
	AddressCardByExpiry  collections.KeySet[collections.Pair[int64, string]]
	RegistrationWindow   collections.Item[types.RegistrationWindow]
	MinerRegisteredTime  collections.Map[string, int64]
	AddressCardEpoch     collections.Map[string, uint64]
	SeatWeight           collections.Map[collections.Pair[string, string], uint64]
	PresenceChecksPassed collections.Map[string, types.PresenceCount]
	// G125: the convictions that withdrew a miner's welcome, keyed (miner, job) (stake.go::welcomeRevoked).
	WelcomeRevoked collections.KeySet[collections.Pair[string, string]]
	// G125: the miners that entered the welcome through the registration cap
	// (stake.go::welcomeAdmitted).
	WelcomeAdmitted collections.KeySet[string]
}

func NewKeeper(
	storeService corestore.KVStoreService,
	cdc codec.Codec,
	addressCodec address.Codec,
	authority []byte,

	bankKeeper types.BankKeeper,
	emissionKeeper types.EmissionKeeper,
	modelRegistryKeeper types.ModelRegistryKeeper,
) Keeper {
	if _, err := addressCodec.BytesToString(authority); err != nil {
		panic(fmt.Sprintf("invalid authority address %s: %s", authority, err))
	}

	sb := collections.NewSchemaBuilder(storeService)
	// One key set, shared by the field and the index that writes it.
	liveJob := collections.NewKeySet(sb, types.LiveJobKey, "live_job", collections.StringKey)
	// G18: the two finish-height stores, shared the same way by their fields and the index that writes them.
	jobFinished := collections.NewKeySet(sb, types.JobFinishedKey, "job_finished", collections.PairKeyCodec(collections.Int64Key, collections.StringKey))
	jobFinishHeight := collections.NewMap(sb, types.JobFinishHeightKey, "job_finish_height", collections.StringKey, collections.Int64Value)

	k := Keeper{
		storeService: storeService,
		cdc:          cdc,
		addressCodec: addressCodec,
		authority:    authority,

		bankKeeper:          bankKeeper,
		emissionKeeper:      emissionKeeper,
		modelRegistryKeeper: modelRegistryKeeper,
		Params:              collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),
		Miner:               collections.NewMap(sb, types.MinerKey, "miner", collections.StringKey, codec.CollValue[types.Miner](cdc)), Job: collections.NewIndexedMap(sb, types.JobKey, "job", collections.StringKey, codec.CollValue[types.Job](cdc), jobIndexes{live: liveJobIndex{set: liveJob}, finished: finishedJobIndex{queue: jobFinished, height: jobFinishHeight}}), LiveJob: liveJob, JobFinished: jobFinished, JobFinishHeight: jobFinishHeight, JobTombstone: collections.NewKeySet(sb, types.JobTombstoneKey, "job_tombstone", collections.StringKey), Pools: collections.NewItem(sb, types.PoolsKey, "pools", codec.CollValue[types.Pools](cdc)), Commit: collections.NewMap(sb, types.CommitKey, "commit", collections.StringKey, codec.CollValue[types.Commit](cdc)), Beacon: collections.NewMap(sb, types.BeaconKey, "beacon", collections.StringKey, codec.CollValue[types.Beacon](cdc)), PendingReveal: collections.NewKeySet(sb, types.PendingRevealKey, "pending_reveal", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)), AvailChallenge: collections.NewItem(sb, types.AvailChallengeKey, "avail_challenge", collections.StringValue), Available: collections.NewKeySet(sb, types.AvailableKey, "available", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)), ValidatorVrfPubkey: collections.NewMap(sb, types.ValidatorVrfKey, "validator_vrf", collections.StringKey, collections.StringValue), AuditCommittee: collections.NewMap(sb, types.AuditCommitteeKey, "audit_committee", collections.StringKey, collections.StringValue), WorkCommittee: collections.NewMap(sb, types.WorkCommitteeKey, "work_committee", collections.StringKey, collections.StringValue), DecentralizedSeed: collections.NewMap(sb, types.DecentralizedSeedKey, "decentralized_seed", collections.Int64Key, collections.BytesValue), DecentralizedSeedContributors: collections.NewMap(sb, types.DecentralizedSeedContributorsKey, "decentralized_seed_contributors", collections.Int64Key, collections.Uint64Value), BlockHash: collections.NewMap(sb, types.BlockHashKey, "block_hash", collections.Int64Key, collections.BytesValue), PendingAudit: collections.NewKeySet(sb, types.PendingAuditKey, "pending_audit", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)), PendingJobExpiry: collections.NewKeySet(sb, types.PendingJobExpiryKey, "pending_job_expiry", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)), MinerOptimisticCount: collections.NewMap(sb, types.MinerOptimisticCountKey, "miner_optimistic_count", collections.StringKey, collections.Uint64Value), AuditSelected: collections.NewKeySet(sb, types.AuditSelectedKey, "audit_selected", collections.StringKey), PendingHeldRelease: collections.NewKeySet(sb, types.PendingHeldReleaseKey, "pending_held_release", collections.StringKey), AuditsOpened: collections.NewItem(sb, types.AuditsOpenedKey, "audits_opened", collections.Uint64Value), HeldSince: collections.NewMap(sb, types.HeldSinceKey, "held_since", collections.StringKey, collections.Uint64Value), CommitteeSince: collections.NewMap(sb, types.CommitteeSinceKey, "committee_since", collections.StringKey, collections.Uint64Value), MinerLastCommitHeight: collections.NewMap(sb, types.MinerLastCommitHeightKey, "miner_last_commit_height", collections.StringKey, collections.Uint64Value), MinerRegisteredHeight: collections.NewMap(sb, types.MinerRegisteredHeightKey, "miner_registered_height", collections.StringKey, collections.Uint64Value), PendingAuditResolve: collections.NewKeySet(sb, types.PendingAuditResolveKey, "pending_audit_resolve", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)), PendingAppealResolve: collections.NewKeySet(sb, types.PendingAppealResolveKey, "pending_appeal_resolve", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)), HeldFee: collections.NewMap(sb, types.HeldFeeKey, "held_fee", collections.StringKey, collections.Uint64Value), HeldBurn: collections.NewMap(sb, types.HeldBurnKey, "held_burn", collections.StringKey, collections.Uint64Value), AvailFailCount: collections.NewMap(sb, types.AvailFailCountKey, "avail_fail_count", collections.StringKey, collections.Uint64Value), AvailFailWindowStart: collections.NewMap(sb, types.AvailFailWindowStartKey, "avail_fail_window_start", collections.StringKey, collections.Uint64Value), DecentralizedSeedContributorPower: collections.NewMap(sb, types.DecentralizedSeedContributorPowerKey, "decentralized_seed_contributor_power", collections.Int64Key, collections.Uint64Value), JobPoolFreezeHeight: collections.NewMap(sb, types.JobPoolFreezeHeightKey, "job_pool_freeze_height", collections.StringKey, collections.Uint64Value), JobAnswerAnchor: collections.NewMap(sb, types.JobAnswerAnchorKey, "job_answer_anchor", collections.StringKey, collections.Uint64Value), PendingDeclaration: collections.NewKeySet(sb, types.PendingDeclarationKey, "pending_declaration", collections.StringKey),
		HeldValidatorShare:       collections.NewMap(sb, types.HeldValidatorShareKey, "held_validator_share", collections.StringKey, collections.Uint64Value),
		HeldTeamShare:            collections.NewMap(sb, types.HeldTeamShareKey, "held_team_share", collections.StringKey, collections.Uint64Value),
		HeldTreasuryShare:        collections.NewMap(sb, types.HeldTreasuryShareKey, "held_treasury_share", collections.StringKey, collections.Uint64Value),
		HeldDemand:               collections.NewMap(sb, types.HeldDemandKey, "held_demand", collections.StringKey, collections.Uint64Value),
		MinerLastPresentEpoch:    collections.NewMap(sb, types.MinerLastPresentEpochKey, "miner_last_present_epoch", collections.StringKey, collections.Uint64Value),
		MinerJudge:               collections.NewKeySet(sb, types.MinerJudgeKey, "miner_judge", collections.StringKey),
		MinerJudgeDeclaredHeight: collections.NewMap(sb, types.MinerJudgeDeclaredHeightKey, "miner_judge_declared_height", collections.StringKey, collections.Uint64Value),
		MinerLastVerdictHeight:   collections.NewMap(sb, types.MinerLastVerdictHeightKey, "miner_last_verdict_height", collections.StringKey, collections.Uint64Value),
		MinerMissedDraws:         collections.NewMap(sb, types.MinerMissedDrawsKey, "miner_missed_draws", collections.StringKey, collections.Uint64Value),
		AvailChallengeHeight:     collections.NewItem(sb, types.AvailChallengeHeightKey, "avail_challenge_height", collections.Int64Value),
		VerdictSeals:             collections.NewMap(sb, types.VerdictSealKey, "verdict_seal", collections.PairKeyCodec(collections.StringKey, collections.StringKey), codec.CollValue[types.VerdictSeal](cdc)),
		VerdictReveals:           collections.NewMap(sb, types.VerdictRevealKey, "verdict_reveal", collections.PairKeyCodec(collections.StringKey, collections.StringKey), codec.CollValue[types.VerdictReveal](cdc)),
		VerdictRounds:            collections.NewMap(sb, types.VerdictRoundKey, "verdict_round", collections.StringKey, codec.CollValue[types.VerdictRound](cdc)),
		PendingVerdictPhase:      collections.NewKeySet(sb, types.PendingVerdictPhaseKey, "pending_verdict_phase", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)),
		JudgeRulesHeight:         collections.NewItem(sb, types.JudgeRulesHeightKey, "judge_rules_height", collections.Int64Value),
		HeldJudgeShare:           collections.NewMap(sb, types.HeldJudgeShareKey, "held_judge_share", collections.StringKey, collections.Uint64Value),
		JudgeSeatUnits:           collections.NewMap(sb, types.JudgeSeatUnitsKey, "judge_seat_units", collections.StringKey, collections.Uint64Value),
		JudgeWeights:             collections.NewMap(sb, types.JudgeWeightsKey, "judge_weights", collections.PairKeyCodec(collections.Uint64Key, collections.StringKey), collections.Uint64Value),
		JudgeWeightsPeriod:       collections.NewItem(sb, types.JudgeWeightsPeriodKey, "judge_weights_period", collections.Uint64Value),
		JudgeTrapRoots:           collections.NewMap(sb, types.JudgeTrapRootsKey, "judge_trap_roots", collections.Uint64Key, collections.StringValue),
		UnwoundHonestDue:         collections.NewMap(sb, types.UnwoundHonestDueKey, "unwound_honest_due", collections.StringKey, collections.Uint64Value),
		FreeUse:                  collections.NewMap(sb, types.FreeUseKey, "free_use", collections.StringKey, codec.CollValue[types.FreeUse](cdc)),
		FreeUseBlock:             collections.NewItem(sb, types.FreeUseBlockKey, "free_use_block", codec.CollValue[types.FreeUse](cdc)),
		UnbondingQueue:           collections.NewMap(sb, types.UnbondingQueueKey, "unbonding_queue", collections.Uint64Key, codec.CollValue[types.UnbondingEntry](cdc)),
		UnbondingByTime:          collections.NewKeySet(sb, types.UnbondingByTimeKey, "unbonding_by_time", collections.PairKeyCodec(collections.Int64Key, collections.Uint64Key)),
		UnbondingByMiner:         collections.NewKeySet(sb, types.UnbondingByMinerKey, "unbonding_by_miner", collections.PairKeyCodec(collections.StringKey, collections.Uint64Key)),
		UnbondingSeq:             collections.NewSequence(sb, types.UnbondingSeqKey, "unbonding_seq"),
		UnbondingHeld:            collections.NewKeySet(sb, types.UnbondingHeldKey, "unbonding_held", collections.TripleKeyCodec(collections.StringKey, collections.Int64Key, collections.Uint64Key)),
		StakeLow:                 collections.NewMap(sb, types.StakeLowKey, "stake_low", collections.StringKey, codec.CollValue[types.StakeLow](cdc)),
		AddressCard:              collections.NewMap(sb, types.AddressCardKey, "address_card", collections.StringKey, codec.CollValue[types.AddressCard](cdc)),
		AddressCardByExpiry:      collections.NewKeySet(sb, types.AddressCardByExpiryKey, "address_card_by_expiry", collections.PairKeyCodec(collections.Int64Key, collections.StringKey)),
		RegistrationWindow:       collections.NewItem(sb, types.RegistrationWindowKey, "registration_window", codec.CollValue[types.RegistrationWindow](cdc)),
		MinerRegisteredTime:      collections.NewMap(sb, types.MinerRegisteredTimeKey, "miner_registered_time", collections.StringKey, collections.Int64Value),
		AddressCardEpoch:         collections.NewMap(sb, types.AddressCardEpochKey, "address_card_epoch", collections.StringKey, collections.Uint64Value),
		SeatWeight:               collections.NewMap(sb, types.SeatWeightKey, "seat_weight", collections.PairKeyCodec(collections.StringKey, collections.StringKey), collections.Uint64Value),
		PresenceChecksPassed:     collections.NewMap(sb, types.PresenceChecksPassedKey, "presence_checks_passed", collections.StringKey, codec.CollValue[types.PresenceCount](cdc)),
		WelcomeRevoked:           collections.NewKeySet(sb, types.WelcomeRevokedKey, "welcome_revoked", collections.PairKeyCodec(collections.StringKey, collections.StringKey)),
		WelcomeAdmitted:          collections.NewKeySet(sb, types.WelcomeAdmittedKey, "welcome_admitted", collections.StringKey)}

	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema

	return k
}

// GetAuthority returns the module's authority.
func (k Keeper) GetAuthority() []byte {
	return k.authority
}
