package types

import "fmt"

// validateSealedJuries checks the sealed juries a genesis carries (epoch 16). A seal or a reveal that
// no handler would have accepted must not enter through the import either: an empty key, a seal that
// is not a sha256 in lowercase hex, a vote outside the enum, round 0, a duplicate, a reveal with no
// seal, or a clock whose reveal phase ends before its commit phase.
func (gs GenesisState) validateSealedJuries() error {
	type seat struct{ jury, miner string }
	seals := make(map[seat]uint64, len(gs.VerdictSeals))
	for _, s := range gs.VerdictSeals {
		if s.JuryKey == "" || s.MinerId == "" || s.Round == 0 || s.ChainId == "" {
			return fmt.Errorf("verdict seal with an empty jury key, an empty miner id, round 0 or an empty chain id")
		}
		if !IsLowerHex(s.Seal, VerdictSealHexLen) {
			return fmt.Errorf("verdict seal of %s on %s is not 64 lowercase hex characters", s.MinerId, s.JuryKey)
		}
		k := seat{s.JuryKey, s.MinerId}
		if _, dup := seals[k]; dup {
			return fmt.Errorf("duplicated verdict seal for %s on %s", s.MinerId, s.JuryKey)
		}
		seals[k] = s.Round
	}
	reveals := make(map[seat]struct{}, len(gs.VerdictReveals))
	for _, r := range gs.VerdictReveals {
		k := seat{r.JuryKey, r.MinerId}
		round, sealed := seals[k]
		if !sealed {
			return fmt.Errorf("verdict reveal of %s on %s has no seal", r.MinerId, r.JuryKey)
		}
		if r.Round != round || !VoteIsKnown(r.Vote) {
			return fmt.Errorf("verdict reveal of %s on %s: round differs from its seal or vote unknown", r.MinerId, r.JuryKey)
		}
		if _, dup := reveals[k]; dup {
			return fmt.Errorf("duplicated verdict reveal for %s on %s", r.MinerId, r.JuryKey)
		}
		reveals[k] = struct{}{}
	}
	rounds := make(map[string]struct{}, len(gs.VerdictRounds))
	for _, e := range gs.VerdictRounds {
		if e.JuryKey == "" || e.Round == 0 || e.RevealBlocksRemaining < e.CommitBlocksRemaining {
			return fmt.Errorf("verdict round of %q: empty key, round 0, or reveal phase ending before the commit phase", e.JuryKey)
		}
		if e.MaxRounds > MaxAuditRounds || (e.MaxRounds > 0 && e.Round > e.MaxRounds) {
			return fmt.Errorf("verdict round of %q: round %d beyond its max_rounds %d (at most %d)", e.JuryKey, e.Round, e.MaxRounds, MaxAuditRounds)
		}
		if _, dup := rounds[e.JuryKey]; dup {
			return fmt.Errorf("duplicated verdict round for %q", e.JuryKey)
		}
		rounds[e.JuryKey] = struct{}{}
	}
	return gs.validateJudgePay()
}

// validateJudgePay checks what can be checked of the judges' pay a genesis carries without the state: no period
// 0, no weight entry after the last period nor above 10000, no duplicate, trap roots of 64 lowercase hex
// characters. It does not apply the checks of MsgPostJudgeWeights and MsgPostTrapRoot that read the chain: the
// bound of a period by the height and the emission epoch (keeper/msg_server_judge_weights.go::maxPostablePeriod)
// needs both, and keeper/genesis.go::checkImportedJudgePeriods applies it to a zero-height import, the one import
// where a carried period can sit above the new heights; nor the cap of entries per list (maxJudgeWeightEntries),
// which bounds one message, while a genesis carries every period's list together.
func (gs GenesisState) validateJudgePay() error {
	for _, e := range gs.JudgeSeatUnits {
		if e.Key == "" {
			return fmt.Errorf("judge seat units with an empty miner id")
		}
	}
	for _, e := range gs.UnwoundHonestDue {
		if e.Key == "" || e.Value == 0 {
			return fmt.Errorf("G90 due with an empty miner id or a zero amount")
		}
	}
	type wk struct {
		period uint64
		miner  string
	}
	weights := make(map[wk]struct{}, len(gs.JudgeWeights))
	for _, e := range gs.JudgeWeights {
		if e.Period == 0 || e.MinerId == "" || e.WeightBps > 10000 || e.Period > gs.JudgeWeightsPeriod {
			return fmt.Errorf("judge weight of %q in period %d: period 0 or after the last period %d, empty id, or weight above 10000",
				e.MinerId, e.Period, gs.JudgeWeightsPeriod)
		}
		k := wk{e.Period, e.MinerId}
		if _, dup := weights[k]; dup {
			return fmt.Errorf("duplicated judge weight of %q in period %d", e.MinerId, e.Period)
		}
		weights[k] = struct{}{}
	}
	roots := make(map[uint64]struct{}, len(gs.JudgeTrapRoots))
	for _, e := range gs.JudgeTrapRoots {
		if e.Period == 0 || !IsLowerHex(e.Root, VerdictSealHexLen) {
			return fmt.Errorf("trap root of period %d: period 0 or not 64 lowercase hex characters", e.Period)
		}
		if _, dup := roots[e.Period]; dup {
			return fmt.Errorf("duplicated trap root for period %d", e.Period)
		}
		roots[e.Period] = struct{}{}
	}
	return nil
}
