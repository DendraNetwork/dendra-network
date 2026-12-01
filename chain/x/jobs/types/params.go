package types

import (
	"encoding/hex"
	"fmt"

	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// NewParams builds a Params instance.
//
// Four positional arguments were dropped along with the proto fields they fed: miner_vest_blocks,
// burn_bps, reporter_bps and demand_client_cap (numbers 6, 8, 9 and 12, now `reserved`). Each of them
// was displayed by `query jobs params` and read by no production line. Because the arguments are
// positional, a call site that was not updated does not compile, so the removal cannot be half-applied.
func NewParams(
	minStake, protocolFeeBps, validatorRewardBps, teamFeeBps,
	minerVestBps, slashLeakBps,
	epochBlocks, workGateBps, feeBurnBps uint64,
) Params {
	return Params{
		MinStake:           minStake,
		ProtocolFeeBps:     protocolFeeBps,
		ValidatorRewardBps: validatorRewardBps,
		TeamFeeBps:         teamFeeBps,
		MinerVestBps:       minerVestBps,
		SlashLeakBps:       slashLeakBps,
		EpochBlocks:        epochBlocks,
		WorkGateBps:        workGateBps,
		FeeBurnBps:         feeBurnBps,
	}
}

// DefaultParams returns the shipped parameter set.
//
// The Go default is verification_mode=1, the optimistic audit, the only mode Validate accepts (G160): the
// redundant mode is refused there. The fields mode 1 requires are set to valid values: the full hold, a
// deferred reveal of one block, an audit rate of 20 %, a dispute window of 10 blocks with a bond equal to
// min_stake (the anchor Validate suggests) and an audit timeout of 240 blocks, after it. Each is the
// mainnet's decided value (dendra/onchain-staging/mainnet-genesis-table.json) except the bond, which follows
// this set's min_stake. A network posts its own values at genesis: the mainnet table names every field
// (app/genesis_mainnet.go), and the docker entrypoint posts these seven.
//
// No absolute committee threshold is written here. Such a figure was once framed around a 5-seat
// committee, and the audit draw targets 15; the bar is relative (⌈2/3 of anchored seats⌉), and an absolute
// number copied into this comment would go stale silently, which is how a bar written for five seats
// ends up applied to fifteen.
func DefaultParams() Params {
	p := NewParams(
		1000,  // min_stake
		1500,  // protocol_fee_bps (15 %)
		5000,  // validator_reward_bps (50 % of the cut)
		2000,  // team_fee_bps (20 % of the cut)
		3000,  // miner_vest_bps (30 %); held back at legacy settlement, with no release schedule
		8000,  // slash_leak_bps (80 %)
		100,   // epoch_blocks
		15000, // work_gate_bps (1.5x)
		500,   // fee_burn_bps (5 % soft burn), burned for real via BurnCoins at settlement
	)
	p.AvailRequireDemand = true // Availability anti-farming is on by default on an incentivised testnet.
	// Governable parameters, all dormant at 0, so the default behaviour is unchanged.
	// Assigning 0 explicitly documents the dormancy; the Go zero value is already 0, so the redundancy
	// is harmless and the intent becomes readable.
	p.SilenceSlashBps = 0 // inert at any value: its reader, keeper/antievasion.go::clawbackPayment, has no production caller
	p.AppealWindow = 0    // 0 = a below-quorum audit retries on audit_resolve_timeout; >0 = appeal deadline first (keeper/audit_sampling.go)
	// audit_min_quorum: 0 falls back to the participation floor (⌈N/2⌉+1) plus the stake majority.
	// Above 0 it is a lower bound on the quorum, not the quorum itself: the effective
	// threshold is max(this parameter, ⌈2/3 x anchored seats⌉) and the stake majority. With a 15-seat
	// draw, an absolute threshold of 4 is 27 %, far from the near-unanimity such a number suggests,
	// which is why the relative term exists.
	p.AuditMinQuorum = 0
	// The optimistic audit (G160), the seven fields Validate reads for mode 1.
	p.VerificationMode = 1
	p.HoldBps = 10000                 // the whole payment held until the audit is final, which Validate requires
	p.CommitteeRevealDelay = 1        // deferred reveal: the seed is fixed on a block after the opening
	p.AuditSampleBps = 2000           // 20 % of the settled jobs audited (floor 500)
	p.DisputeWindow = 10              // blocks a settled job stays open to a dispute
	p.DisputeBond = p.MinStake        // an unfounded dispute forfeits it, so disputing is never free
	p.AuditResolveTimeout = 240       // after the dispute window, so adjudication runs before the timeout
	p.CommitteeMinVrfContributors = 0 // 0 = no floor (dormant); >0 = a decentralised seed built from fewer than N contributors raises an alert and falls back, never halts the chain
	// Slashable availability (AppHash challenge, ECVRF proof when a vrf_pubkey is anchored). All
	// dormant at 0: inert until AvailEpochBlocks is set and these parameters are posted.
	p.AvailThresholdBps = 0   // validated only, read by nothing: no semantic check on the challenge at any value
	p.AvailDeadlineBlocks = 0 // 0 = no challenge is due; >0 = blocks granted to answer
	p.AvailSlashBps = 0       // 0 = no availability slash; >0 = fraction of the stake slashed
	p.AvailSlashMax = 0       // 0 = no cap; >0 = absolute cap (udndr) on the availability slash
	p.AvailFailWindow = 0     // 0 = quorum never reached; >0 = sliding window over which failures are counted
	p.AvailFailK = 0          // 0 = never slash (full false-positive protection); >0 = failures required within the window
	// The audit unwind. Written explicitly though it is the zero value, because dormant is a decision
	// here: shipping the unwind armed would choose, on the operator's behalf, how long a debt may stay
	// unresolvable on their network, a number the code cannot derive. 0 keeps every deferral
	// byte-identical to the behaviour before this parameter existed.
	p.AuditUnwindBlocks = 0
	// Consensus epoch 15: five fields, all dormant at 0, which is also what the upgrade
	// migration writes. Each one's zero is named here so that the dormant behaviour is a decision.
	p.MinKitVersion = 0            // 0 = every presence proof accepted, whatever kit it declares
	p.JudgeVerdictWindowBlocks = 0 // 0 = the juror freshness window (keeper/judge.go)
	p.JudgeMissedDrawsMax = 0      // 0 = the compiled count of draws (keeper/judge.go)
	p.AvailSampleBps = 0           // 0 = every bonded miner owes a proof at every availability epoch
	p.CommitteeMinVrfPowerBps = 0  // 0 = the compiled two-thirds power bar (keeper/decentralized_seed.go)
	// Consensus epoch 16, the judges (params_judges.go). Off here; the mainnet genesis arms them
	// (app/genesis_mainnet.go).
	p.SealedVerdicts = false                         // false = verdicts in the open, the epoch 15 behaviour
	p.VerdictCommitBlocks = 0                        // read only when sealed_verdicts is true, which then requires > 0
	p.VerdictRevealBlocks = 0                        // read only when sealed_verdicts is true, which then requires > 0
	p.AuditMaxRounds = 0                             // read only when sealed_verdicts is true, which then requires 1 to 4
	p.JudgePayMode = JudgePayMode_JUDGE_PAY_MODE_OFF // no seat counted, nobody paid
	p.JudgeShareBps = 0                              // nothing kept for the judges
	p.JudgeWeightsSigner = ""                        // no list accepted
	p.UnwoundHonestPayBps = 0                        // G90 off: an unwound primary is paid nothing (the mainnet genesis arms 5000)
	// The model registry wave (G68). The values of a given network belong to its genesis.
	p.MaxServedModels = DefaultMaxServedModels
	p.MinKitFloorNoticeBlocks = DefaultMinKitFloorNoticeBlocks
	p.FreeMsgsPerMinerPerBlock = DefaultFreeMsgsPerMinerPerBlock
	p.FreeMsgsPerBlock = DefaultFreeMsgsPerBlock
	p.FreeTxMaxGas = DefaultFreeTxMaxGas
	// Epoch 16: the stake group is required (params_stake.go); the three others ship absent, off.
	st := DefaultStakeParams()
	p.Stake = &st
	// G16, the early declaration of an unserved job (keeper/msg_server_declare_unserved.go). Off: the escrow
	// of a job nobody served waits for job_expiry_blocks, the behaviour before the field.
	p.JobEarlyExpiryBlocks = 0
	return p
}

// The fee-free work quota (R153). A miner sends a commit, a verdict or a presence proof a few times per
// block at most; the per-block cap bounds what the exemption can put in one block whatever the number of
// identities. MaxFree* bound what governance can post.
const (
	DefaultFreeMsgsPerMinerPerBlock uint64 = 8
	DefaultFreeMsgsPerBlock         uint64 = 2_000
	DefaultFreeTxMaxGas             uint64 = 2_000_000
	MaxFreeMsgsPerMinerPerBlock     uint64 = 1_000
	MaxFreeMsgsPerBlock             uint64 = 100_000
	MaxFreeTxMaxGas                 uint64 = 100_000_000
)

// DefaultMinKitFloorNoticeBlocks is one day of ~5 s blocks: the notice before a raise of the kit floor.
const DefaultMinKitFloorNoticeBlocks uint64 = 17_280

// DefaultMaxServedModels lets a miner declare a few models at once, the ones it runs and the ones it
// preloads; MaxServedModelsCap bounds the list a miner record can carry.
const (
	DefaultMaxServedModels uint64 = 8
	MaxServedModelsCap     uint64 = 64
)

// validateModelWave checks the parameters of the model registry wave (G68).
func (p Params) validateModelWave() error {
	if p.MaxServedModels > MaxServedModelsCap {
		return fmt.Errorf("max_served_models must be <= %d, got %d", MaxServedModelsCap, p.MaxServedModels)
	}
	// A zero notice would let a vote raise the kit floor in its own block and cut every honest miner
	// still on the previous kit at once.
	if p.MinKitFloorNoticeBlocks == 0 || p.MinKitFloorNoticeBlocks > 1<<32 {
		return fmt.Errorf("min_kit_floor_notice_blocks must be in [1, 4294967296], got %d", p.MinKitFloorNoticeBlocks)
	}
	if (p.NextMinKitVersion == 0) != (p.NextMinKitVersionHeight == 0) {
		return fmt.Errorf("next_min_kit_version and next_min_kit_version_height are set together or not at all")
	}
	if p.NextMinKitVersionHeight > 1<<62 {
		return fmt.Errorf("next_min_kit_version_height too large: %d", p.NextMinKitVersionHeight)
	}
	if p.FreeMsgsPerMinerPerBlock > MaxFreeMsgsPerMinerPerBlock || p.FreeMsgsPerBlock > MaxFreeMsgsPerBlock ||
		p.FreeTxMaxGas > MaxFreeTxMaxGas {
		return fmt.Errorf("free work quota above its bound (per miner <= %d, per block <= %d, gas <= %d)",
			MaxFreeMsgsPerMinerPerBlock, MaxFreeMsgsPerBlock, MaxFreeTxMaxGas)
	}
	return nil
}

// Validate checks the parameter set.
func (p Params) Validate() error {
	// ClaimSubsidy scales demand; keep its gate within emission's existing 10x ceiling.
	if p.WorkGateBps > 100000 {
		return fmt.Errorf("work_gate_bps > 100000")
	}
	// OpenJob converts the reveal delay to int64; keep the same 2^32-block horizon as emission.
	if p.CommitteeRevealDelay > 1<<32 {
		return fmt.Errorf("committee_reveal_delay > 4294967296")
	}
	// AdjudicateDispute adds a signed window; bound its duration within the 2^32-block horizon.
	if p.DisputeWindow > 1<<32 {
		return fmt.Errorf("dispute_window > 4294967296")
	}
	// Audit scheduling converts the timeout to int64; bound it within the 2^32-block horizon.
	if p.AuditResolveTimeout > 1<<32 {
		return fmt.Errorf("audit_resolve_timeout > 4294967296")
	}
	// Appeal scheduling converts the window to int64; bound it within the 2^32-block horizon.
	if p.AppealWindow > 1<<32 {
		return fmt.Errorf("appeal_window > 4294967296")
	}
	// Jury floors and draw sizes convert to int; MaxInt32 also fits on 32-bit builds.
	if p.AuditMinQuorum > 1<<31-1 {
		return fmt.Errorf("audit_min_quorum > 2147483647")
	}
	if p.ProtocolFeeBps > 10000 {
		return fmt.Errorf("protocol_fee_bps > 10000")
	}
	// Bound each term before adding so a wrapped sum cannot accept an invalid cut.
	if p.ValidatorRewardBps > 10000 || p.TeamFeeBps > 10000 {
		return fmt.Errorf("validator_reward_bps and team_fee_bps must each be <= 10000")
	}
	if p.ValidatorRewardBps+p.TeamFeeBps > 10000 {
		return fmt.Errorf("validator+team > 100%% of the cut")
	}
	if p.MinerVestBps > 10000 {
		return fmt.Errorf("miner_vest_bps > 10000")
	}
	if p.AvailPayoutBps > 10000 {
		return fmt.Errorf("avail_payout_bps > 10000")
	}
	// A slash above 100 % of a bond, or a burn above 100 % of a fee, underflows a uint64.
	// Nine bps parameters were bounded from above here and these two were not: `slash_leak_bps` had only
	// a floor (2500, in optimistic mode) and `fee_burn_bps` had no bound at all. Measured: `Validate`
	// returned nil at 20000 for both, a permissionless `VerifySemantic` then succeeded, and the punished
	// miner's bond went from 1000 to 18446744073709550616 while the Treasury was credited 2000 coins that
	// do not exist. The slashed cheater became by far the largest bond on the chain, and the audit jury
	// draw reads the raw stake (no assignment cap applies there), so it would take every seat offered.
	//
	// A single mistyped percent-for-bps posts this: 80 % is 8000, but 80000 is what a percent-shaped
	// habit writes. Four of the seven slash sites are permissionless, so once the parameter is in, anyone
	// triggers it for the price of gas.
	//
	// The work gate scales demand rather than splitting a total, so its separate cap allows 15000.
	if p.SlashLeakBps > 10000 {
		return fmt.Errorf("slash_leak_bps > 10000: a slash cannot exceed the bond it takes from (uint64 underflow: the punished miner would end up with the largest stake on the chain)")
	}
	if p.FeeBurnBps > 10000 {
		return fmt.Errorf("fee_burn_bps > 10000: a burn cannot exceed the fee it is taken from (uint64 underflow on the distributable remainder)")
	}
	// The order of the two vitality windows is an invariant.
	// `juror_freshness_blocks` (stop summoning) must come before `miner_prune_blocks` (evict from the
	// registry). The reverse order evicts a miner the chain still considers summonable as a juror, which
	// is inconsistent in itself and puts the second guard of `hasOpenObligation` in a state nobody
	// designed for. Both are governable, and checking their values in isolation is not
	// enough: a parameter whose relative order carries meaning must be bounded.
	// 0 still means "compiled-in constant", and the windows compared are the ones in force
	// (vitality_defaults.go): a freshness posted above the compiled prune window, with the prune left at 0,
	// is the same inversion as two posted values in the wrong order.
	if p.EffectiveMinerPruneBlocks() < p.EffectiveJurorFreshnessBlocks() {
		return fmt.Errorf("miner_prune_blocks in force (%d) < juror_freshness_blocks in force (%d): this evicts from the registry a miner still summonable as a juror (0 selects the compiled window)",
			p.EffectiveMinerPruneBlocks(), p.EffectiveJurorFreshnessBlocks())
	}
	// A second ordering relation, distinct from the one above. The pool freeze bounds
	// eligibility by the job's age (a miner registered after the job opened will never judge it), and
	// eviction bounds it by inactivity. If `miner_prune_blocks < dispute_window`, the registry evicts the
	// jurors the freeze still allows to judge, and a job old enough becomes unjudgeable. The degradation
	// is a deferral, never a sanction, but it is real and silent. This relation and the one above
	// (`prune >= juror_freshness`) do not imply each other, and enforcing one leaves the other open.
	// The prune window compared is the one in force; a dispute window at 0 compares nothing.
	// A third ordering relation, on the same dormant pattern (a pair of zeros
	// compares nothing). An unwind age below the resolve timeout fires before the audit has had its own
	// scheduled retry, so the retention would be undone while the verification it waits for is still
	// pending: the parameter would replace the deferral instead of bounding it, the opposite of what the
	// record decides. The bar is derived from the timeout already in Params and never retyped:
	// `auditDeferStride` lives in the keeper, and copying its value here is how two numbers stop agreeing.
	if p.AuditUnwindBlocks > 0 && p.AuditResolveTimeout > 0 && p.AuditUnwindBlocks < p.AuditResolveTimeout {
		return fmt.Errorf("audit_unwind_blocks (%d) < audit_resolve_timeout (%d): the retention would be unwound before the audit it waits for has been retried even once",
			p.AuditUnwindBlocks, p.AuditResolveTimeout)
	}
	if prune := p.EffectiveMinerPruneBlocks(); p.DisputeWindow > 0 && prune < p.DisputeWindow {
		return fmt.Errorf("miner_prune_blocks in force (%d) < dispute_window (%d): this evicts from the registry the only jurors the pool freeze still allows to judge this job (0 selects the compiled window)",
			prune, p.DisputeWindow)
	}
	if p.CommitteeSeedSource > 1 {
		return fmt.Errorf("committee_seed_source must be 0 (fallback) or 1 (decentralised vrf)")
	}
	if p.VrfBeaconPubkey != "" {
		if b, err := hex.DecodeString(p.VrfBeaconPubkey); err != nil || len(b) != 32 {
			return fmt.Errorf("invalid vrf_beacon_pubkey (expected 32 hex-encoded bytes)")
		}
	}
	// Optimistic verification, the only mode accepted (G160). The redundant mode settles on equal result
	// strings (keeper/msg_server_payout.go::Payout, keeper/msg_server_finalize_job.go::FinalizeJob). Since G154
	// a primary commit anchors the hash of its embedding, which names the miner
	// (embedding_hash.go::EmbeddingHash), so two honest miners never post the same string: the only majority
	// left is accounts posting the same string, and a few identities posting 64 zeros take the stake. Its code
	// stays, unreachable: a genesis (GenesisState.Validate, keeper/genesis.go::InitGenesis) and every parameter
	// vote (keeper/msg_update_params.go::UpdateParams) pass through here.
	if p.VerificationMode == 0 {
		return fmt.Errorf("verification_mode=0 is refused: the redundant mode settles on equal result strings, and since G154 honest miners never anchor the same one, so only accounts posting the same string form a majority; verification_mode must be 1 (optimistic)")
	}
	if p.VerificationMode > 1 {
		return fmt.Errorf("verification_mode must be 1 (optimistic)")
	}
	if p.AuditSampleBps > 10000 {
		return fmt.Errorf("audit_sample_bps > 10000")
	}
	// Anti-evasion: in optimistic mode the audit must be able to end in a slash. Without
	// these cross bounds the optimistic slash is inert even when enabled: with no sample no job is
	// ever audited, and if the resolve timeout is not strictly after the dispute window, auto
	// resolution (clawback or vindication) fires before adjudication is admissible.
	if p.VerificationMode == 1 {
		if p.AuditSampleBps == 0 {
			return fmt.Errorf("verification_mode=1 requires audit_sample_bps > 0 (otherwise no audit is ever drawn)")
		}
		if p.DisputeWindow == 0 {
			return fmt.Errorf("verification_mode=1 requires dispute_window > 0")
		}
		// Deterrence floor, following the pattern "armed implies the full machinery". Without
		// it, governance can post slash_leak_bps=0 on an armed optimistic chain: a caught cheater loses
		// nothing, so cheating and self-dealing become +EV, and neither Validate nor the wash invariant
		// catches it (that invariant guards the subsidy wash, not the slash). The floor of 2500 (25 % of
		// the stake) is structural, meaning "never symbolic"; the exact -EV economics at around 10 %
		// audit are calibrated elsewhere (shipped value 8000). Redundant mode is untouched.
		if p.SlashLeakBps < 2500 {
			return fmt.Errorf("verification_mode=1 requires slash_leak_bps >= 2500 (deterrence must never be symbolic; shipped value 8000)")
		}
		if p.AuditSampleBps < 500 {
			return fmt.Errorf("verification_mode=1 requires audit_sample_bps >= 500 (below a 5%% audit rate, cheating is +EV again even at full slash)")
		}
		// Lower bound on `audit_min_quorum`, a parameter that previously had none.
		// It drives more than the slash, which the ⌈2/3⌉ of anchored seats protects: through
		// `effectiveSlashFloor` it also drives the vindication floor. At 1, a single juror was enough to
		// release a cheater's held payment and deny the client its refund, so governance could disarm
		// half the guarantee without naming it. The floor matches `auditSlashFloor()` on the keeper side
		// (⌈AuditLegacyFloorBasis/2⌉+1 = 4); shipped value 4. 0 remains allowed: it is the explicit
		// fallback, not a silent weakening.
		if p.AuditMinQuorum > 0 && p.AuditMinQuorum < AuditFallbackFloor {
			return fmt.Errorf("verification_mode=1 requires audit_min_quorum >= 4 when it is governed (below this floor an isolated juror vindicates a cheater; 0 selects the fallback floor)")
		}
		// Disputing must never be free. Opening a dispute escrows `dispute_bond`, and an unfounded
		// dispute forfeits it; at 0 the forfeiture forfeits nothing, so disputing every settled job
		// costs only gas. Optimistic mode requires `dispute_window > 0` (bound above), so "mode 1
		// with a zero bond" is reachable and would disarm an advertised guard.
		if p.DisputeWindow > 0 && p.DisputeBond == 0 {
			return fmt.Errorf("verification_mode=1 requires dispute_bond > 0 (disputes are active: without a bond, disputing is free and the anti-grief forfeiture forfeits nothing; suggested anchor: min_stake)")
		}
		// The committee seed must not be predictable by the party the committee judges.
		//
		// A deferred reveal is required, and a decentralised seed does not replace it.
		//
		// The two settings answer different attackers, which is why only one of them is mandatory:
		//   - `committee_seed_source = 1` makes the seed an aggregate no single actor controls. That
		//     defends against the job creator, which is a party to the transaction and nothing more.
		//   - `committee_reveal_delay > 0` keeps the seed empty at open time and fixes it later on the
		//     AppHash of a future block. Only that one defends against the proposer.
		//
		// With `delay = 0` the seed is fixed inside the opening block, and the proposer composes that
		// block: it reads the pending MsgOpenJob, assembles the vote extensions the seed is built from,
		// and chooses the block time the legacy seed is built from. It therefore knows the committee
		// before it commits to proposing, and can reorder or withhold until the draw suits it. A
		// decentralised source does not change that: being unable to pick the value alone does not
		// prevent seeing it before acting.
		//
		// In redundant mode (k=3) peer divergence limits the gain; in optimistic mode the audit
		// committee is the only verification, so choosing it amounts to choosing the verdict.
		if p.CommitteeRevealDelay == 0 {
			return fmt.Errorf("verification_mode=1 requires committee_reveal_delay>0 (deferred reveal): with a zero delay the committee seed is fixed inside the opening block, which the proposer composes: it reads the pending job, builds the seed and knows the committee before proposing. committee_seed_source=1 does not substitute: it stops a single actor from picking the seed, and does nothing against a proposer who sees it in time to act")
		}
		// The whole miner payment is held until the audit is final (R114).
		//
		// The optimistic settlement (keeper/msg_server_settle_semantic.go::SettleSemantic) holds
		// `minerNet * hold_bps / 10000` and sends the rest to the primary at once, while the audit draw
		// is only scheduled for the next block. When the audit convicts, the clawback
		// (keeper/antievasion.go::refundRetainedToClient) can refund only what the module still holds:
		// the held part, the retained cut and the deferred burn. The part already paid stays with the
		// cheater, and the slash pays the client back for it (`refundOwed = fee - refunded` in
		// slashCheatedPrimary, `refundFee` in the adjudication), so the penalty that reaches the
		// Treasury shrinks by exactly what the cheater kept: a caught cheat costs the slash minus the
		// unheld payment instead of the whole slash. An audit that never concludes ends in the unwind
		// (keeper/audit_unwind.go), which also refunds only the retention and leaves the paid part with
		// the miner, unverified. The jury-floor exemption already assumes the full hold
		// (keeper/pool_freeze.go::enoughEligibleMinersToVerify, `p.HoldBps >= 10000`). Redundant mode
		// pays after peer comparison and is untouched.
		if p.HoldBps != 10000 {
			return fmt.Errorf("verification_mode=1 requires hold_bps = 10000 (got %d): below the full hold the miner is paid part of the fee before its audit, and a convicted cheater keeps that part while the slash refunds it to the client, so the penalty shrinks by what was kept", p.HoldBps)
		}
	}

	// A dispute that can be opened must have a deadline, in every mode.
	// `DisputeVerdict` gates only on `dispute_window`, and the appointment that guarantees an open
	// dispute cannot hang forever is booked only `if audit_resolve_timeout > 0`. The handler explains
	// why it books that appointment: the re-adjudication pool is N-5, so too few or silent jurors would
	// leave the job `+disputed` forever, a state nothing can move it out of. In k=3 mode nothing coupled
	// the two, so `dispute_window > 0` with `audit_resolve_timeout = 0` was one MsgUpdateParams away:
	// a dispute opened there escrows its bond, marks the job, receives no appointment at any height,
	// and is still open a hundred thousand blocks later (dispute_deadline_unarmed_test.go).
	// The clause sits outside the mode-1 block because its reason does not depend on the mode; its
	// scope is set by the braces, whatever the indentation suggests.
	// `>` rather than `> 0`: a timeout at or below the dispute window resolves before adjudication
	// can run, the reason the mode-1 clause already gave. The defaults are 0/0, so a dormant dispute
	// system trips nothing here.
	if p.DisputeWindow > 0 && p.AuditResolveTimeout <= p.DisputeWindow {
		return fmt.Errorf("dispute_window > 0 requires audit_resolve_timeout > dispute_window (a dispute that can be opened must have a deadline: without it a job with too few or silent jurors stays +disputed for ever; below the window the timeout would resolve before adjudication)")
	}
	// A contributor floor with no source to guard is inert, and therefore misleading.
	// `committee_min_vrf_contributors` is only read on the decentralised seed path
	// (`committeeBaseSeedSourced`). Posted while `committee_seed_source != 1`, it is never evaluated:
	// governance believes it has required a decentralisation floor, and there is none.
	// This holds in all modes.
	if p.CommitteeMinVrfContributors > 0 && p.CommitteeSeedSource != 1 {
		return fmt.Errorf("committee_min_vrf_contributors > 0 requires committee_seed_source=1 (without a decentralised VRF seed this floor is never evaluated, so the guard would be advertised as active while doing nothing)")
	}
	// Anti-evasion bounds. All inactive at the dormant value 0.
	if p.SilenceSlashBps > 10000 {
		return fmt.Errorf("silence_slash_bps > 10000")
	}
	// appeal_window: an appeal (late reveal) only makes sense after a resolve timeout. At 0 (dormant)
	// it constrains nothing.
	if p.AppealWindow > 0 && p.AuditResolveTimeout == 0 {
		return fmt.Errorf("appeal_window > 0 requires audit_resolve_timeout > 0")
	}
	// A quorum may exceed the committee size; its upper bound only protects integer conversion.
	// hold_bps is the fraction (bps) of the optimistic payment held until finality. Dormant at 0.
	if p.HoldBps > 10000 {
		return fmt.Errorf("hold_bps > 10000")
	}
	// Slashable availability. Bounds inactive at the dormant value 0.
	// Availability divides signed heights by the epoch and measures elapsed blocks from
	// epoch*epoch_blocks for deadlines. Cap both durations at 2^32 blocks, the emission
	// horizon too, so conversion to int64 stays positive; zero keeps its dormant meaning.
	if p.AvailEpochBlocks > 1<<32 {
		return fmt.Errorf("avail_epoch_blocks > 4294967296")
	}
	if p.AvailDeadlineBlocks > 1<<32 {
		return fmt.Errorf("avail_deadline_blocks > 4294967296")
	}
	if p.AvailThresholdBps > 10000 {
		return fmt.Errorf("avail_threshold_bps > 10000")
	}
	if p.AvailSlashBps > 10000 {
		return fmt.Errorf("avail_slash_bps > 10000")
	}
	if p.AvailFailK > 0 && p.AvailFailWindow < p.AvailFailK {
		return fmt.Errorf("avail_fail_window must be >= avail_fail_k (otherwise the failure quorum is unreachable)")
	}
	// Activation coherence: an armed availability slash (avail_slash_bps>0) requires the whole
	// machinery, otherwise it is either inert or dangerous through false positives. With everything
	// at 0 (dormant), none of these constraints apply.
	if p.AvailSlashBps > 0 {
		if p.AvailEpochBlocks == 0 {
			return fmt.Errorf("avail_slash_bps > 0 requires avail_epoch_blocks > 0 (with no challenge epoch the slash is inert)")
		}
		if p.AvailDeadlineBlocks == 0 {
			return fmt.Errorf("avail_slash_bps > 0 requires avail_deadline_blocks > 0 (with no deadline a challenge never expires, so a failure is never recorded)")
		}
		if p.AvailFailK == 0 || p.AvailFailWindow == 0 {
			return fmt.Errorf("avail_slash_bps > 0 requires avail_fail_k > 0 and avail_fail_window > 0 (false-positive protection: an isolated failure must never slash)")
		}
		// The sliding window is stored as a 64-bit bitmask, so W <= 64 when armed. Above that the keeper
		// would silently clamp to 64 and the calibration would be wrong; refusing is better than quietly
		// measuring something else.
		if p.AvailFailWindow > 64 {
			return fmt.Errorf("avail_fail_window > 64 (the sliding window is a 64-bit bitmask; reduce W or lengthen avail_epoch_blocks)")
		}
	}
	if err := p.validateEpoch14(); err != nil {
		return err
	}
	if err := p.validateEarlyExpiry(); err != nil {
		return err
	}
	if err := p.validateJobRetention(); err != nil {
		return err
	}
	if err := p.validateEpoch15(); err != nil {
		return err
	}
	if err := p.validateJudges(); err != nil {
		return err
	}
	if err := p.validateEpoch16(); err != nil {
		return err
	}
	return p.validateModelWave()
}

// VrfContributorPowerFloorBps is the compiled power bar of the decentralised seed: two thirds of the
// commit power, the BFT bar. The keeper applies it under its own name
// (`decentralized_seed.go::MinVrfContributorPowerBps`); this package cannot import the keeper, so the
// number is named here as well and a keeper test asserts that the two agree, the pattern of
// `AuditFallbackFloor`. Validate reads it as the lower bound of the governed `committee_min_vrf_power_bps`.
const VrfContributorPowerFloorBps = 6667

// validateEpoch15 bounds the five fields epoch 15 added. Same pattern as epoch 14: 0 always validates,
// and a posted value states the direction in which it may move.
func (p Params) validateEpoch15() error {
	// judge_verdict_window_blocks: below juror_freshness_blocks a judge would lose its seat by the
	// window while vitality still summons it; the record keeps the judge window at or above the
	// vitality window. A judge window at 0 compares nothing, since it is then the freshness window itself
	// (keeper/judge.go::effectiveJudgeVerdictWindow); a posted one is compared to the freshness in force,
	// the compiled window when juror_freshness_blocks is 0 (vitality_defaults.go). No upper bound: a wide
	// window only keeps a judge summonable longer, and eviction ends it anyway.
	if fresh := p.EffectiveJurorFreshnessBlocks(); p.JudgeVerdictWindowBlocks > 0 && p.JudgeVerdictWindowBlocks < fresh {
		return fmt.Errorf("judge_verdict_window_blocks (%d) < juror_freshness_blocks in force (%d): a judge would lose its seat by the window while vitality still summons it (0 selects the freshness window)",
			p.JudgeVerdictWindowBlocks, fresh)
	}
	// judge_missed_draws_max is a count of draws: 1 is the strictest posted value (one missed draw
	// excludes) and 0 selects the compiled count. No upper bound, and the direction is written: a high
	// value weakens only the exclusion by count, and the verdict window still applies, so no value
	// makes a mute seat permanent.
	// min_kit_version is an integer the operator's kit declares. The chain cannot know the kit
	// numbers, so it has no bound; 0 is the only value with a meaning the chain reads (dormant).
	if p.AvailSampleBps > 10000 {
		return fmt.Errorf("avail_sample_bps > 10000")
	}
	if v := p.CommitteeMinVrfPowerBps; v > 0 {
		if v < VrfContributorPowerFloorBps || v > 10000 {
			return fmt.Errorf("committee_min_vrf_power_bps %d out of [%d, 10000]: the power bar of the decentralised seed may be raised above two thirds, never lowered below it (0 selects the compiled bar)",
				v, VrfContributorPowerFloorBps)
		}
		// The same rule as committee_min_vrf_contributors: the bar is only evaluated on the
		// decentralised seed path, and posted anywhere else it would be advertised as active while
		// doing nothing.
		if p.CommitteeSeedSource != 1 {
			return fmt.Errorf("committee_min_vrf_power_bps > 0 requires committee_seed_source=1 (without a decentralised VRF seed this bar is never evaluated)")
		}
	}
	return nil
}

// AuditFallbackFloor is the jury floor `effectiveSlashFloor` returns when `audit_min_quorum` is 0.
// The keeper derives it (`auditSlashFloor()`, from AuditLegacyFloorBasis); this package cannot import
// the keeper, so the number is named here once and a keeper test asserts that the two agree. Validate
// reads it for the mode-1 quorum floor instead of a bare 4, since a bare number in two packages drifts.
const AuditFallbackFloor = 4

// effectiveAuditFloor mirrors the keeper's `effectiveSlashFloor` for bounds that live here.
func (p Params) effectiveAuditFloor() uint64 {
	if p.AuditMinQuorum > 0 {
		return p.AuditMinQuorum
	}
	return AuditFallbackFloor
}

// JobExpiryFallbackBlocks is the expiry the keeper applies when `job_expiry_blocks` is 0
// (keeper/policy_params.go::effectiveJobExpiry returns keeper/job_expiry.go::jobExpiryBlocks, which is this
// constant). It is named here because Validate bounds `job_early_expiry_blocks` by the effective expiry and
// this package cannot import the keeper; the keeper reads it rather than repeating the number, so the two
// cannot drift.
const JobExpiryFallbackBlocks uint64 = 100_000

// effectiveJobExpiryBlocks mirrors keeper/policy_params.go::effectiveJobExpiry for the bounds that live here.
func (p Params) effectiveJobExpiryBlocks() uint64 {
	if p.JobExpiryBlocks > 0 {
		return p.JobExpiryBlocks
	}
	return JobExpiryFallbackBlocks
}

// validateEarlyExpiry bounds `job_early_expiry_blocks` (G16, keeper/msg_server_declare_unserved.go). 0 keeps
// the declaration off and always validates. The value is the answer window of a work committee: the keeper
// counts it from the first block in which a commit of a member is accepted (the block after the answer
// anchor, keeper/work_committee.go::recordAnswerAnchor), not from the opening, so a late or deferred reveal
// moves the start with it and never shortens the window. A posted value lies strictly between two bounds:
//   - above `committee_reveal_delay`: no longer what protects the window, since the count starts once the
//     committee can answer, but kept as its floor. The delay is the shortest wait the chain itself imposes
//     before a committee exists; a window below it would refund on the scale of the draw's own latency, and
//     loosening the bound would admit values that every genesis validated so far refused;
//   - below the effective `job_expiry_blocks`: the expiry pass refunds at the expiry, counted from the
//     opening, so a declaration there could only race it. The ceiling also keeps the value within the
//     10 000 000 blocks `job_expiry_blocks` is held to, so the keeper's height arithmetic stays far from any
//     overflow.
//
// Between the two the value is a choice, not a bound the chain can derive: too short refunds jobs whose miner
// is merely slow, and their answers then go unpaid.
func (p Params) validateEarlyExpiry() error {
	v := p.JobEarlyExpiryBlocks
	if v == 0 {
		return nil
	}
	if v <= p.CommitteeRevealDelay {
		return fmt.Errorf("job_early_expiry_blocks (%d) <= committee_reveal_delay (%d): a job could be declared unserved before its committee could answer (0 keeps the declaration off)",
			v, p.CommitteeRevealDelay)
	}
	if exp := p.effectiveJobExpiryBlocks(); v >= exp {
		return fmt.Errorf("job_early_expiry_blocks (%d) >= the effective job_expiry_blocks (%d): the declaration must come before the expiry (0 keeps the declaration off)",
			v, exp)
	}
	return nil
}

// JobRetentionMaxBlocks is the ceiling of a posted `job_retention_blocks`, the 2^32-block horizon of the other
// windows: the keeper converts it to int64 against the block height (keeper/job_prune.go::pruneFinishedJobs).
const JobRetentionMaxBlocks uint64 = 1 << 32

// validateJobRetention bounds `job_retention_blocks` (G18, keeper/job_prune.go::pruneFinishedJobs). 0 keeps the
// deletion off and always validates. A posted value is at most JobRetentionMaxBlocks and at least each window
// the chain keeps open on a job, so a job is never deleted while one of them can still read it:
//   - the effective `job_expiry_blocks`: the expiry appointment OpenJob books at the opening
//     (keeper/msg_server_open_job.go::OpenJob, keeper/policy_params.go::effectiveJobExpiry) is due before a job
//     finished after its opening can be deleted;
//   - `dispute_window`: the window a dispute runs before it can be adjudicated
//     (keeper/msg_server_adjudicate.go::AdjudicateDispute); a paid job is open to a dispute
//     (keeper/msg_server_dispute.go::DisputeVerdict) for at least that long after it finished;
//   - `audit_resolve_timeout` and `appeal_window`: the deadlines of an audit and of its appeal
//     (keeper/audit_sampling.go::runAuditResolveTimeout, ::runAppealResolveTimeout);
//   - `audit_unwind_blocks`: the age at which a retention stuck in audit is unwound
//     (keeper/audit_unwind.go::unwindStrandedRetention).
//
// The deletion pass also re-checks every obligation a job still carries before deleting it
// (keeper/job_prune.go::jobObligation), so these bounds are the floor of the setting, not the only guard.
func (p Params) validateJobRetention() error {
	v := p.JobRetentionBlocks
	if v == 0 {
		return nil
	}
	if v > JobRetentionMaxBlocks {
		return fmt.Errorf("job_retention_blocks (%d) > %d (0 keeps the deletion off)", v, JobRetentionMaxBlocks)
	}
	for _, w := range []struct {
		name   string
		blocks uint64
	}{
		{"the effective job_expiry_blocks", p.effectiveJobExpiryBlocks()},
		{"dispute_window", p.DisputeWindow},
		{"audit_resolve_timeout", p.AuditResolveTimeout},
		{"appeal_window", p.AppealWindow},
		{"audit_unwind_blocks", p.AuditUnwindBlocks},
	} {
		if v < w.blocks {
			return fmt.Errorf("job_retention_blocks (%d) < %s (%d): a finished job could be deleted while that window can still read it (0 keeps the deletion off)",
				v, w.name, w.blocks)
		}
	}
	return nil
}

// validateEpoch14 bounds the five fields epoch 14 added (team_address and four former constants).
//
// Each keeps the module's dormant pattern: 0 or empty selects the compiled behaviour and is always
// valid, so a genesis that omits them validates as before. A posted value is bounded on both sides: a
// lower bound alone lets governance post a value that makes the mechanism vanish, and an upper bound
// alone lets it post one that empties the network.
func (p Params) validateEpoch14() error {
	if p.TeamAddress != "" {
		// Prefix-agnostic on purpose: Validate runs in genesis tooling and in tests before the app sets
		// the Bech32 prefix, so decoding against the global config would refuse a valid `dm1...` address
		// there and accept a foreign-prefix one in production. What matters is that the string names an
		// account: a checksum and a 20- or 32-byte payload.
		if _, bz, err := bech32.DecodeAndConvert(p.TeamAddress); err != nil || (len(bz) != 20 && len(bz) != 32) {
			return fmt.Errorf("team_address %q is not a valid account address (bech32, 20 or 32 bytes): the team share would have nowhere to go", p.TeamAddress)
		}
	}
	// job_expiry_blocks: an unserved job's escrow returns to the client after this many blocks.
	// Too short, and a miner that is merely slow loses a job it was about to serve; it must also
	// outlast the reveal delay, or a job could expire before its committee exists.
	if v := p.JobExpiryBlocks; v > 0 {
		// The existing 10-million-block ceiling also keeps the signed expiry duration representable.
		if v < 100 || v > 10_000_000 {
			return fmt.Errorf("job_expiry_blocks %d out of [100, 10000000] (0 selects the compiled default)", v)
		}
		if v <= p.CommitteeRevealDelay {
			return fmt.Errorf("job_expiry_blocks (%d) <= committee_reveal_delay (%d): a job would expire before its committee is revealed", v, p.CommitteeRevealDelay)
		}
	}
	// work_committee_size is the redundancy factor in mode 0, where settlement needs a strict majority
	// of a complete committee: below 3 a single answer settles alone. In mode 1 only the primary is
	// paid and 1 is legitimate. The ceiling bounds an O(miners) draw that runs in the EndBlocker.
	if v := p.WorkCommitteeSize; v > 0 {
		if v > 15 {
			return fmt.Errorf("work_committee_size %d > 15 (0 selects the compiled default)", v)
		}
		if p.VerificationMode == 0 && v < 3 {
			return fmt.Errorf("work_committee_size %d < 3 in redundant mode: a strict majority of fewer than three answers is one answer", v)
		}
	}
	// assignment_stake_cap_multiple: 1 removes stake weighting from the work draw (a decision
	// left open), and far above the observed spread the cap stops capping anything.
	if v := p.AssignmentStakeCapMultiple; v > 0 && v > 100 {
		return fmt.Errorf("assignment_stake_cap_multiple %d > 100 (0 selects the compiled default of 2)", v)
	}
	// audit_committee_draw_size: fewer seats than the floor a hard decision needs makes the slash and
	// the vindication unreachable by construction. A clamp in the keeper would hide that silently;
	// refusing the posted value says it.
	if v := p.AuditCommitteeDrawSize; v > 0 {
		if v < p.effectiveAuditFloor() || v > 64 {
			return fmt.Errorf("audit_committee_draw_size %d out of [%d, 64]: below the effective jury floor no audit can ever conclude (0 selects the compiled default)", v, p.effectiveAuditFloor())
		}
	}
	return nil
}

// WashSubsidyNegativeEV reports whether wash volume is strictly -EV under this parameter set.
//
// `Demand` (team + treasury per job, credited when the client differs from the operator, see
// settle_semantic.go) unlocks a WorkPool subsidy capped at `Demand x WorkGateBps/10000` (see
// x/emission). That counter cannot tell an external buyer from a Sybil self-dealer: two addresses
// are indistinguishable on-chain, so this is the oracle problem and it has no on-chain solution.
// Settlement volume therefore stays a proxy for demand and is never proof of traction.
//
// The real risk is an emission drain, and a drain only exists if washing becomes +EV. Per washed job
// the operator loses what it cannot get back, to unlock only `WorkGateBps x (team+treasury)`.
//
// What it cannot get back changed at epoch 14. The validators' share used to stay in
// the module as a counter; it is now sent to `fee_collector` at finality and x/distribution pays it to
// whoever stakes. A washer that is also a staker gets that share back in proportion to its stake, so
// the cost that holds for every outside washer is what no staker receives: the team share, the
// treasury share and the burn. This bound assumes the worst case for an outsider, a washer holding the
// whole stake, because the stake split is a reading and not a parameter.
//
// It does not hold for the holder of `team_address`. That holder gets the team share back as well;
// with most of the stake too (a single-validator relaunch), its cost falls to treasury + burn, and the
// shipped gate makes washing +EV for it (break-even near work_gate_bps 12 666 under the shipped
// split). That is an insider drain of the work subsidy that no parameter here can price,
// because the insider also controls governance; this guard is not a protection against the operator.
// As long as (the fee factor cancels out)
//
//	WorkGateBps x (team+treasury)  <  (team + treasury + burn)
//
// washing is strictly -EV and there is no drain. This depends on the parameters: a governance increase
// of work_gate_bps, or a shift of the cut split towards team/treasury, could break the -EV property
// silently, so a test pins it (params_invariant_test.go). It is an economic guard; an on-chain
// anti-Sybil mechanism is not achievable.
//
// Everything is in bps of the fee F, which cancels: with V = ValidatorRewardBps, team+treasury =
// ProtocolFeeBps x (10000 - V) / 10000 and burn = FeeBurnBps. Multiplying both sides by 10000^2:
//
//	-EV  <=>  WorkGateBps x ProtocolFeeBps x (10000 - V)  <  (ProtocolFeeBps x (10000 - V) + FeeBurnBps x 10000) x 10000
//
// The epoch-13 form counted the whole cut as lost (`(ProtocolFeeBps + FeeBurnBps) x 10000^2`). It
// allowed work_gate_bps up to 26666 at the shipped split; this one allows 16666. The shipped 15000
// passes both, with a narrower margin under the true flow.
//
// `workGateBps` is the same gate x/emission applies; it is passed as an argument to avoid an import
// cycle between the two modules.
func (p Params) WashSubsidyNegativeEV(workGateBps uint64) bool {
	vr := p.ValidatorRewardBps
	if vr > 10000 {
		vr = 10000 // Validate already bounds validator+team at 10000; defensive clamp against underflow.
	}
	// team+treasury, on the 10000^2 * F scale. math.Int keeps everything overflow-proof even if governance
	// posts an absurd work_gate_bps.
	nonStaker := math.NewIntFromUint64(p.ProtocolFeeBps).Mul(math.NewIntFromUint64(10000 - vr))
	lhs := math.NewIntFromUint64(workGateBps).Mul(nonStaker) // subsidy unlocked, on the 10000^3 * F scale
	if lhs.IsZero() {
		return true // Nothing is unlocked (work_gate=0 or no cut), so no drain is possible: parameters are safe.
	}
	rhs := nonStaker.Add(math.NewIntFromUint64(p.FeeBurnBps).Mul(math.NewIntFromUint64(10000))).
		Mul(math.NewIntFromUint64(10000)) // what no staker gets back, on the same 10000^3 * F scale
	return lhs.LT(rhs)
}
