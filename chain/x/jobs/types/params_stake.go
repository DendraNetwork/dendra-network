package types

import (
	"fmt"
	"math"
	"math/big"

	"github.com/cosmos/cosmos-sdk/types/bech32"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// Epoch 16, the stake. Five nullable groups of Params (fields 60 to 64), each read through its
// accessor below. An absent group reads as the zero value of every field: the keeper never fills a
// gap with a compiled number. The stake group is the exception that proves the rule: its caps are a
// security criterion, so Validate refuses a parameter set without it instead of reading zeros.

// StakeOrZero is the stake group, or its zero value.
func (p Params) StakeOrZero() StakeParams {
	if p.Stake == nil {
		return StakeParams{}
	}
	return *p.Stake
}

// OpenPhaseOrZero is the open phase group, or its zero value (the phase off).
func (p Params) OpenPhaseOrZero() OpenPhaseParams {
	if p.OpenPhase == nil {
		return OpenPhaseParams{}
	}
	return *p.OpenPhase
}

// RegistrationCapOrZero is the registration cap group, or its zero value (the cap off).
func (p Params) RegistrationCapOrZero() RegistrationCapParams {
	if p.RegistrationCap == nil {
		return RegistrationCapParams{}
	}
	return *p.RegistrationCap
}

// CardProofOrZero is the card proof group, or its zero value (no attestor, no reader requires a card).
func (p Params) CardProofOrZero() CardProofParams {
	if p.CardProof == nil {
		return CardProofParams{}
	}
	return *p.CardProof
}

// durationCeiling bounds every duration in seconds of epoch 16, so that adding one to a unix time held
// in an int64 can never overflow.
const durationCeiling = 1 << 32

// maxUnbondingEntriesCeiling bounds the queue entries of one miner: a slash walks them.
const maxUnbondingEntriesCeiling = 100

// DefaultStakeParams is the shipped stake group. The two caps and the unbonding delay are the values
// of the launch economy (200 DNDR, 14 days, docs/ECONOMIE-MAINNET.md §4); the newcomer rules ship
// dormant (newcomer_seconds 0), since their price cap is a decision still open, and a genesis that
// wants them writes all three.
func DefaultStakeParams() StakeParams {
	return StakeParams{
		DrawCapUdndr:             200_000_000,
		JuryCapUdndr:             200_000_000,
		UnbondingSeconds:         14 * 24 * 3600,
		MaxUnbondingEntries:      7,
		ZeroStakeDrawWeightUdndr: 5_000_000,
	}
}

// validateEpoch16 bounds the five groups epoch 16 added.
func (p Params) validateEpoch16() error {
	if p.Stake == nil {
		return fmt.Errorf("stake is required: its draw and jury caps are a security criterion, and an absent cap would read as zero")
	}
	s := *p.Stake
	if s.DrawCapUdndr == 0 || s.JuryCapUdndr == 0 {
		return fmt.Errorf("stake.draw_cap_udndr and stake.jury_cap_udndr must both be above 0 (a cap is not a switch)")
	}
	if s.UnbondingSeconds == 0 || s.UnbondingSeconds > durationCeiling {
		return fmt.Errorf("stake.unbonding_seconds %d out of [1, %d]: a withdrawal must stay slashable for some time", s.UnbondingSeconds, uint64(durationCeiling))
	}
	if s.MaxUnbondingEntries == 0 || s.MaxUnbondingEntries > maxUnbondingEntriesCeiling {
		return fmt.Errorf("stake.max_unbonding_entries %d out of [1, %d]", s.MaxUnbondingEntries, maxUnbondingEntriesCeiling)
	}
	if s.ZeroStakeDrawWeightUdndr > s.DrawCapUdndr {
		return fmt.Errorf("stake.zero_stake_draw_weight_udndr %d > stake.draw_cap_udndr %d: an entrant would weigh more than the cap", s.ZeroStakeDrawWeightUdndr, s.DrawCapUdndr)
	}
	// A dispute can be opened dispute_window blocks after a job is paid, and its slash reaches a withdrawal
	// only while the entry is still in the queue: the queue must outlast the window, at the target block
	// interval the chain cannot guarantee (x/chaintime).
	if p.DisputeWindow > 0 && p.DisputeWindow*chaintime.TargetBlockSeconds > s.UnbondingSeconds {
		return fmt.Errorf("dispute_window %d blocks (%d s at the target interval) outlasts stake.unbonding_seconds %d: a withdrawal would be paid before a dispute could reach it",
			p.DisputeWindow, p.DisputeWindow*chaintime.TargetBlockSeconds, s.UnbondingSeconds)
	}
	// A judge alone needs at most what a miner needs (R273 d): an identity that does both reads min_stake, and a
	// judge's minimum above it would make judging alone dearer than doing both.
	if s.JudgeMinStakeUdndr > p.MinStake {
		return fmt.Errorf("stake.judge_min_stake_udndr %d > min_stake %d: a judge alone would need more than an identity that mines and judges", s.JudgeMinStakeUdndr, p.MinStake)
	}
	if s.NewcomerSeconds > durationCeiling {
		return fmt.Errorf("stake.newcomer_seconds > %d", uint64(durationCeiling))
	}
	if s.NewcomerAuditBps > 10000 {
		return fmt.Errorf("stake.newcomer_audit_bps > 10000")
	}

	o := p.OpenPhaseOrZero()
	if o.HeldPayBps > 10000 {
		return fmt.Errorf("open_phase.held_pay_bps > 10000")
	}
	if o.HeldPaySeconds > durationCeiling {
		return fmt.Errorf("open_phase.held_pay_seconds > %d", uint64(durationCeiling))
	}
	if o.Enabled {
		if o.EntryStakeUdndr > p.MinStake {
			return fmt.Errorf("open_phase.entry_stake_udndr %d > min_stake %d: the ramp would go down", o.EntryStakeUdndr, p.MinStake)
		}
		if o.EndTime <= 0 {
			return fmt.Errorf("open_phase.end_time must be set: the phase ends by itself, never by a vote it waits for")
		}
		if o.RampStartTime > o.RampEndTime || o.RampEndTime > o.EndTime {
			return fmt.Errorf("open_phase requires ramp_start_time <= ramp_end_time <= end_time (got %d, %d, %d)", o.RampStartTime, o.RampEndTime, o.EndTime)
		}
		if o.HeldPayBps > 0 && o.HeldPaySeconds == 0 {
			return fmt.Errorf("open_phase.held_pay_bps > 0 requires held_pay_seconds > 0: a pay held for no time is not held")
		}
		if o.PresenceFloorStakeUdndr > p.MinStake {
			return fmt.Errorf("open_phase.presence_floor_stake_udndr %d > min_stake %d: a miner the phase welcomes, below min_stake, would count for more than one at min_stake", o.PresenceFloorStakeUdndr, p.MinStake)
		}
		// The welcome ends at min_stake (keeper/stake.go::openPhaseWelcomes). Below it a miner weighs at least the
		// entry weight in the work draw and, in optimistic mode, takes the jobs up to the newcomer cap over the
		// jobs it holds open; at it, the miner weighs its own stake and takes the jobs that stake covers. Topping
		// a stake up to min_stake must lose neither: min_stake is at least the entry weight, and in optimistic mode
		// at least the stake that covers a job of the cap, the largest sum the cap lets a welcomed miner hold.
		if p.MinStake < s.ZeroStakeDrawWeightUdndr {
			return fmt.Errorf("min_stake %d < stake.zero_stake_draw_weight_udndr %d with the open phase on: a miner that tops its stake up to min_stake would weigh less in the work draw than one just below it", p.MinStake, s.ZeroStakeDrawWeightUdndr)
		}
		// The same two rules for a judge alone (R273 d), whose welcome ends at its own minimum: below it a juror
		// weighs at least the entry weight (keeper/stake.go::jurorWeight), and the judge's ramp starts at the entry
		// stake as the miner's does. 0 is min_stake, bound above.
		if j := s.JudgeMinStakeUdndr; j > 0 {
			if j < s.ZeroStakeDrawWeightUdndr {
				return fmt.Errorf("stake.judge_min_stake_udndr %d < stake.zero_stake_draw_weight_udndr %d with the open phase on: a judge that tops its stake up to its minimum would weigh less on a jury than one just below it", j, s.ZeroStakeDrawWeightUdndr)
			}
			if o.EntryStakeUdndr > j {
				return fmt.Errorf("open_phase.entry_stake_udndr %d > stake.judge_min_stake_udndr %d: the judge's ramp would go down", o.EntryStakeUdndr, j)
			}
		}
		if p.VerificationMode == 1 && p.MinStake < p.NashMinStake(s.NewcomerMaxFeeUdndr) {
			return fmt.Errorf("min_stake %d < %d, the own stake that covers a job of stake.newcomer_max_fee_udndr %d (audit_sample_bps %d, slash_leak_bps %d), with the open phase on in optimistic mode: a miner that tops its stake up to min_stake would lose the jobs up to the cap",
				p.MinStake, p.NashMinStake(s.NewcomerMaxFeeUdndr), s.NewcomerMaxFeeUdndr, p.AuditSampleBps, p.SlashLeakBps)
		}
		// The welcome's audit threshold is taken at the cap (keeper/audit_sampling.go::welcomeAuditThreshold): the
		// take H* = ceil((10000 - a) x cap / a) at which an undrawn cheat on a job of the cap stops paying, a = the
		// ordinary rate of that job. It must cover every smaller fee f: the take that fee asks,
		// ceil((10000 - a(f)) x f / a(f)), may not be above H*, or a welcomed miner at H* cheats it at a profit.
		// With the adaptive rate in its continuous form, a(f) = audit_sample_bps x (1 + f / audit_adaptive), that take
		// grows with f only for f < audit_adaptive x (sqrt(10000 / audit_sample_bps) - 1): the first rule. The chain's
		// rate is a staircase (keeper/audit_sampling.go::baseAuditBps adds floor(s x f / A)), and at each step the take
		// drops, so a cap at the start of a step can still leave the end of the step before it uncovered: the second
		// rule checks the end of every step below the cap, in the keeper's integers. The first bounds the steps the
		// second walks. A constant rate (audit_adaptive 0) and a full audit (audit_sample_bps 10000) leave no step:
		// no rule then.
		if p.VerificationMode == 1 && p.AuditAdaptive > 0 && p.AuditSampleBps < 10000 && !welcomeCapUnderAdaptiveBound(p.AuditSampleBps, p.AuditAdaptive, s.NewcomerMaxFeeUdndr) {
			return fmt.Errorf("stake.newcomer_max_fee_udndr %d is not below audit_adaptive %d x (sqrt(10000 / audit_sample_bps %d) - 1), at most %s, with the open phase on in optimistic mode: the welcome's audit threshold, taken at the cap, would not cover the smaller fees",
				s.NewcomerMaxFeeUdndr, p.AuditAdaptive, p.AuditSampleBps, welcomeCapAdaptiveMax(p.AuditSampleBps, p.AuditAdaptive))
		}
		if p.VerificationMode == 1 && p.AuditAdaptive > 0 && p.AuditSampleBps < 10000 {
			if fee, take, threshold, uncovered := welcomeCapUncovered(p.AuditSampleBps, p.AuditAdaptive, s.NewcomerMaxFeeUdndr); uncovered {
				return fmt.Errorf("stake.newcomer_max_fee_udndr %d leaves a smaller fee uncovered: a job of %s udndr asks a take of %s, above the %s the welcome's audit threshold takes at the cap (audit_sample_bps %d, audit_adaptive %d), with the open phase on in optimistic mode",
					s.NewcomerMaxFeeUdndr, fee, take, threshold, p.AuditSampleBps, p.AuditAdaptive)
			}
		}
	}

	r := p.RegistrationCapOrZero()
	if r.Enabled {
		if r.WindowSeconds == 0 || r.WindowSeconds > durationCeiling {
			return fmt.Errorf("registration_cap.window_seconds %d out of [1, %d]", r.WindowSeconds, uint64(durationCeiling))
		}
		if r.CapPerWindow == 0 {
			return fmt.Errorf("registration_cap.cap_per_window must be above 0: a cap of zero closes registration")
		}
	}

	c := p.CardProofOrZero()
	if c.Attestor != "" {
		// Prefix-agnostic, as team_address: Validate also runs before the app sets the prefix.
		if _, bz, err := bech32.DecodeAndConvert(c.Attestor); err != nil || (len(bz) != 20 && len(bz) != 32) {
			return fmt.Errorf("card_proof.attestor %q is not a valid account address", c.Attestor)
		}
		if c.MaxValiditySeconds == 0 || c.MaxValiditySeconds > durationCeiling {
			return fmt.Errorf("card_proof.max_validity_seconds %d out of [1, %d]", c.MaxValiditySeconds, uint64(durationCeiling))
		}
	}
	if (c.RequiredForDraw || c.RequiredForPresence || c.RequiredForJury) && c.Attestor == "" {
		return fmt.Errorf("card_proof requires a card with no attestor: nobody could ever hold one, and the readers that require it would be empty")
	}

	// The prorata counts the challenges of avail_epoch_blocks. A proof must also land inside the
	// challenge's own window: with no deadline, a proof of the block that closes a challenge window
	// would be counted after the presence window it belongs to has closed (x/emission closes it in its
	// BeginBlock, before the block's transactions).
	if pr := p.PresenceProrataOrZero(); pr.Enabled {
		if p.AvailEpochBlocks == 0 {
			return fmt.Errorf("presence_prorata is on and avail_epoch_blocks is 0: no availability challenge would measure presence")
		}
		if p.AvailDeadlineBlocks == 0 || p.AvailDeadlineBlocks >= p.AvailEpochBlocks {
			return fmt.Errorf("presence_prorata requires 0 < avail_deadline_blocks < avail_epoch_blocks (got %d and %d): a proof must land inside its challenge window", p.AvailDeadlineBlocks, p.AvailEpochBlocks)
		}
	}
	return nil
}

// NashMinStake is the smallest own stake S for which cheating on jobs whose fees sum to fee is -EV under the
// optimistic audit:
//
//	audit_sample_bps x slash_leak_bps x S  >  (10000 - audit_sample_bps) x 10000 x fee
//
// the inequality the OpenJob guard has always used. It is the one computation of it: the draw reads it per miner
// (keeper/stake.go::coversJob, through keeper/stake.go::nashMinStake) and validateEpoch16 reads it for the open
// phase. The product is computed in big integers, since it does not fit 64 bits. With no audit or no slash no
// stake suffices, and the answer is MaxUint64; so is a stake that does not fit 64 bits.
func (p Params) NashMinStake(fee uint64) uint64 {
	a, l := p.AuditSampleBps, p.SlashLeakBps
	if a >= 10000 {
		return 0 // everything is audited: the inequality holds for any stake above 0, and 0 is safe here
	}
	if a == 0 || l == 0 {
		return math.MaxUint64
	}
	rhs := new(big.Int).Mul(new(big.Int).SetUint64(10000-a), big.NewInt(10000))
	rhs.Mul(rhs, new(big.Int).SetUint64(fee))
	den := new(big.Int).Mul(new(big.Int).SetUint64(a), new(big.Int).SetUint64(l))
	s := new(big.Int).Quo(rhs, den)
	s.Add(s, big.NewInt(1)) // strict: the smallest S with a*l*S > rhs
	if !s.IsUint64() {
		return math.MaxUint64
	}
	return s.Uint64()
}

// welcomeCapUnderAdaptiveBound says whether cap < adaptive x (sqrt(10000 / sample) - 1), in integers:
// sample x (cap + adaptive)^2 < 10000 x adaptive^2, both sides positive. Big integers, since the squares do not fit
// 64 bits. Callers pass 0 < sample < 10000 and adaptive > 0.
func welcomeCapUnderAdaptiveBound(sample, adaptive, cap uint64) bool {
	a := new(big.Int).SetUint64(adaptive)
	lhs := new(big.Int).Add(new(big.Int).SetUint64(cap), a)
	lhs.Mul(lhs, lhs)
	lhs.Mul(lhs, new(big.Int).SetUint64(sample))
	rhs := new(big.Int).Mul(a, a)
	rhs.Mul(rhs, big.NewInt(10000))
	return lhs.Cmp(rhs) < 0
}

// welcomeCapAdaptiveMax is the largest cap welcomeCapUnderAdaptiveBound accepts, for the error message:
// isqrt(ceil(10000 x adaptive^2 / sample) - 1) - adaptive, "none" when even a zero cap is refused.
func welcomeCapAdaptiveMax(sample, adaptive uint64) string {
	a := new(big.Int).SetUint64(adaptive)
	x := new(big.Int).Mul(a, a)
	x.Mul(x, big.NewInt(10000))
	s := new(big.Int).SetUint64(sample)
	q, r := new(big.Int).QuoRem(x, s, new(big.Int))
	if r.Sign() == 0 {
		q.Sub(q, big.NewInt(1))
	}
	m := new(big.Int).Sqrt(q)
	m.Sub(m, a)
	if m.Sign() < 0 {
		return "none"
	}
	return m.String()
}

// welcomeCapMaxSteps bounds the steps welcomeCapUncovered walks. Under the first rule, floor(s x cap / A) is below
// sqrt(10000 x s) - s, at most 2500 (s = 2500); a count above this bound is refused rather than walked.
const welcomeCapMaxSteps = 10000

// welcomeRate is keeper/audit_sampling.go::baseAuditBps with audit_adaptive > 0: s + floor(s x fee / A), at most
// 10000.
func welcomeRate(s, adaptive uint64, fee *big.Int) *big.Int {
	r := new(big.Int).Mul(new(big.Int).SetUint64(s), fee)
	r.Quo(r, new(big.Int).SetUint64(adaptive))
	r.Add(r, new(big.Int).SetUint64(s))
	if r.Cmp(big.NewInt(10000)) > 0 {
		r.SetInt64(10000)
	}
	return r
}

// welcomeTake is the take keeper/audit_sampling.go::welcomeAuditThreshold computes for a job of fee:
// ceil((10000 - a) x fee / a), a = welcomeRate; 0 at a full audit. Callers keep s > 0, so a > 0.
func welcomeTake(s, adaptive uint64, fee *big.Int) *big.Int {
	a := welcomeRate(s, adaptive, fee)
	t := new(big.Int).Sub(big.NewInt(10000), a)
	t.Mul(t, fee)
	t.Add(t, new(big.Int).Sub(a, big.NewInt(1)))
	return t.Quo(t, a)
}

// welcomeCapUncovered returns the first fee below the cap whose take is above the take at the cap, with both takes,
// and whether there is one. Within a step of the rate (one value of floor(s x f / A)) the take grows with the fee, so
// only the last fee of each step below the cap is checked: ceil((q + 1) x A / s) - 1 for step q. A count of steps
// past welcomeCapMaxSteps is reported as uncovered at the cap itself.
func welcomeCapUncovered(s, adaptive, capFee uint64) (fee, take, threshold *big.Int, uncovered bool) {
	c := new(big.Int).SetUint64(capFee)
	threshold = welcomeTake(s, adaptive, c)
	bigS, bigA := new(big.Int).SetUint64(s), new(big.Int).SetUint64(adaptive)
	steps := new(big.Int).Mul(bigS, c)
	steps.Quo(steps, bigA)
	if !steps.IsUint64() || steps.Uint64() > welcomeCapMaxSteps {
		return c, threshold, threshold, true
	}
	for q := uint64(0); q <= steps.Uint64(); q++ {
		end := new(big.Int).Mul(new(big.Int).SetUint64(q+1), bigA)
		end.Add(end, new(big.Int).Sub(bigS, big.NewInt(1)))
		end.Quo(end, bigS)
		end.Sub(end, big.NewInt(1))
		if end.Cmp(c) >= 0 {
			break
		}
		if end.Sign() <= 0 {
			continue
		}
		if t := welcomeTake(s, adaptive, end); t.Cmp(threshold) > 0 {
			return end, t, threshold, true
		}
	}
	return nil, nil, nil, false
}

// PresenceProrataOrZero is the presence prorata group, or its zero value (the prorata off).
func (p Params) PresenceProrataOrZero() PresenceProrataParams {
	if p.PresenceProrata == nil {
		return PresenceProrataParams{}
	}
	return *p.PresenceProrata
}

// CheckPresenceCadence is the rule between the two modules that GPU presence depends on: x/emission pays
// it once per emission epoch of emissionEpochBlocks blocks, and x/jobs measures it by the challenges of
// avail_epoch_blocks. When GPU presence is paid (gpuPaid), it refuses:
//   - avail_epoch_blocks 0: no challenge measures it;
//   - with the prorata on, an emission epoch that is not a whole number of challenge windows;
//   - with the prorata on, forgiven_checks at or above the challenges of one emission epoch.
//
// x/jobs applies it to its own MsgUpdateParams, x/emission to its (through the presence source), the
// mainnet genesis builder to the table, and the presence source to every window it pays.
func CheckPresenceCadence(p Params, emissionEpochBlocks uint64, gpuPaid bool) error {
	if !gpuPaid {
		return nil
	}
	eb := p.AvailEpochBlocks
	if eb == 0 {
		return fmt.Errorf("GPU presence is paid and avail_epoch_blocks is 0: no availability challenge measures it")
	}
	pr := p.PresenceProrataOrZero()
	if !pr.Enabled {
		return nil
	}
	if emissionEpochBlocks == 0 || emissionEpochBlocks%eb != 0 {
		return fmt.Errorf("the emission epoch (%d blocks) is not a whole number of availability windows (%d blocks)", emissionEpochBlocks, eb)
	}
	if n := emissionEpochBlocks / eb; pr.ForgivenChecks >= n {
		return fmt.Errorf("presence_prorata.forgiven_checks %d is at or above the %d challenges of one emission epoch", pr.ForgivenChecks, n)
	}
	return nil
}
