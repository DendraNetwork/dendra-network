package types

import (
	"fmt"

	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// MaxAuditRounds bounds audit_max_rounds.
const MaxAuditRounds = 4

// minVerdictRevealBlocks is the shortest reveal phase a sealed jury may have. A reveal is simulated (`--gas auto`)
// on the state of the last committed block and delivered one block later at the earliest, and RevealVerdict checks
// commit_end < h <= reveal_end at both (keeper/msg_server_verdict.go): with one block no height passes both, and no
// client that simulates its transactions could reveal.
const minVerdictRevealBlocks = 2

// validateJudges bounds the fields consensus epoch 16 added for the judges of the genesis (params.proto
// fields 70 to 79). Each mechanism has its own switch; a duration is never "0 = compiled value": a
// switch that is armed requires every duration it reads to be posted.
func (p Params) validateJudges() error {
	// An enforced model registry requires sealed verdicts (G8, follow-up s13). With juries in the open, a human
	// dispute on an optimistic job can be decided without the judge, by the re-inference of the job's model
	// (the M4 fallback of keeper/msg_server_adjudicate.go::AdjudicateDispute, on the redo jury's re-commits).
	// Under an enforced registry the revocation of the job's judge refuses that adjudication as well
	// (keeper/audit_judge_revoked.go::auditUnjudgeable), and the dispute closes at its deadline
	// (closeRevokedJudgeAudits): a cheater the re-inference would have convicted is paid. Sealed, a redo jury
	// takes no re-commit in the open (keeper/msg_server_commit.go::CreateCommit), so the path does not exist.
	// Refused here rather than in the keeper, so that no write path can store the pair: a rule added after a
	// genesis would make the stored state of that network invalid.
	if p.EnforceModelRegistry && !p.SealedVerdicts {
		return fmt.Errorf("enforce_model_registry requires sealed_verdicts: with juries voting in the open, the revocation of a job's judge would also close the re-inference of its model, which decides a dispute without the judge")
	}
	// Both phases are converted to int64 heights by the keeper (audit_round.go::openSealedRound), so
	// they share the 2^32-block horizon of every other duration in this module.
	if p.VerdictCommitBlocks > 1<<32 {
		return fmt.Errorf("verdict_commit_blocks > 4294967296")
	}
	if p.VerdictRevealBlocks > 1<<32 {
		return fmt.Errorf("verdict_reveal_blocks > 4294967296")
	}
	if p.SealedVerdicts {
		if p.VerdictCommitBlocks == 0 || p.VerdictRevealBlocks == 0 {
			return fmt.Errorf("sealed_verdicts requires verdict_commit_blocks > 0 and verdict_reveal_blocks > 0 (a phase of zero blocks accepts no vote)")
		}
		if p.VerdictRevealBlocks < minVerdictRevealBlocks {
			return fmt.Errorf("verdict_reveal_blocks %d < %d with sealed_verdicts: a reveal is simulated at the last committed height and lands at the next one, and a phase of one block holds no such pair",
				p.VerdictRevealBlocks, minVerdictRevealBlocks)
		}
		// 0 rounds would be a jury that never votes; above 4 the stake an attacker needs keeps falling
		// with every replacement (closeCommitPhase states the cost of one), for a liveness the measured
		// participation does not ask for.
		if p.AuditMaxRounds < 1 || p.AuditMaxRounds > MaxAuditRounds {
			return fmt.Errorf("audit_max_rounds %d out of [1, %d] with sealed_verdicts (1 = no replacement round)", p.AuditMaxRounds, MaxAuditRounds)
		}
		// The unwind must not fire before a sealed jury has finished voting, in its last possible
		// round: it would refund the client of an audit whose verdict was still being opened.
		if span := p.AuditMaxRounds*p.VerdictCommitBlocks + p.VerdictRevealBlocks; p.AuditUnwindBlocks > 0 && span > p.AuditUnwindBlocks {
			return fmt.Errorf("audit_max_rounds x verdict_commit_blocks + verdict_reveal_blocks (%d) > audit_unwind_blocks (%d): the unwind would fire while the sealed jury still votes",
				span, p.AuditUnwindBlocks)
		}
	}
	return p.validateJudgePay()
}

// validateJudgePay bounds the judges' pay (fields 74 to 76) and G90 (field 78).
func (p Params) validateJudgePay() error {
	if p.UnwoundHonestPayBps > 10000 {
		return fmt.Errorf("unwound_honest_pay_bps %d > 10000 (a share of the miner's retained part)", p.UnwoundHonestPayBps)
	}
	switch p.JudgePayMode {
	case JudgePayMode_JUDGE_PAY_MODE_OFF, JudgePayMode_JUDGE_PAY_MODE_PRESENCE, JudgePayMode_JUDGE_PAY_MODE_WEIGHTED:
	default:
		return fmt.Errorf("judge_pay_mode %d is not a known mode", p.JudgePayMode)
	}
	// The share comes out of the miner's part, which must stay above zero for a settlement to happen.
	// Read only when a share is posted, so that every parameter set valid before this field stays valid.
	if p.JudgeShareBps > 10000 || (p.JudgeShareBps > 0 && p.FeeBurnBps+p.ProtocolFeeBps+p.JudgeShareBps >= 10000) {
		return fmt.Errorf("fee_burn_bps + protocol_fee_bps + judge_share_bps = %d must stay below 10000 (the miner's part)",
			p.FeeBurnBps+p.ProtocolFeeBps+p.JudgeShareBps)
	}
	// A mode that pays needs a share to pay from: with none, the judges would be announced as paid
	// and receive only the complement of a share that is zero, that is nothing.
	if p.JudgePayMode != JudgePayMode_JUDGE_PAY_MODE_OFF && p.JudgeShareBps == 0 {
		return fmt.Errorf("judge_pay_mode is on and judge_share_bps is 0: the judges would be paid nothing")
	}
	if p.JudgePayMode == JudgePayMode_JUDGE_PAY_MODE_WEIGHTED {
		if p.JudgeWeightsSigner == "" {
			return fmt.Errorf("judge_pay_mode weighted requires judge_weights_signer (no list, no pay)")
		}
	}
	// Prefix-agnostic, as team_address is checked: Validate runs where the chain prefix may be unset.
	if p.JudgeWeightsSigner != "" {
		if _, bz, err := bech32.DecodeAndConvert(p.JudgeWeightsSigner); err != nil || (len(bz) != 20 && len(bz) != 32) {
			return fmt.Errorf("judge_weights_signer %q is not a valid account address (bech32, 20 or 32 bytes)", p.JudgeWeightsSigner)
		}
	}
	return nil
}
