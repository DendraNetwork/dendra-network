package types

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// Sealed verdicts (consensus epoch 16).
//
// A seat commits to its vote before any vote is public, then opens the commitment. The commitment
// binds the chain, the job, the seat, the jury, the round and the vote, and carries a salt: with four
// possible votes and no salt, anyone could recompute the four candidate seals of a seat and read its
// vote the moment it is committed. With a 32-byte salt the seal says nothing until it is opened.
//
// The salt is fixed at 32 bytes written as 64 lowercase hex characters, and the integers are written
// in canonical decimal, so one vote has exactly one seal: a second encoding of the same vote would be
// a second valid opening of the same commitment.

// VerdictSealDomain separates this commitment from every other hash the chain computes.
const VerdictSealDomain = "dendra/verdict-seal/v1|"

// VerdictSaltHexLen is the length of a salt as the reveal carries it: 32 bytes in lowercase hex.
const VerdictSaltHexLen = 2 * 32

// VerdictSealHexLen is the length of a seal: a SHA-256 in lowercase hex.
const VerdictSealHexLen = 2 * sha256.Size

// SealOf is the one definition of a seal. The handler that accepts a reveal and any off-chain judge
// compute it from the same function, so the two cannot drift.
func SealOf(chainID, jobID, minerID string, jury JuryKind, round uint64, vote VerdictVote, saltHex string) string {
	pre := VerdictSealDomain + chainID + "|" + jobID + "|" + minerID + "|" +
		strconv.FormatInt(int64(jury), 10) + "|" + strconv.FormatUint(round, 10) + "|" +
		strconv.FormatInt(int64(vote), 10) + "|" + saltHex
	sum := sha256.Sum256([]byte(pre))
	return hex.EncodeToString(sum[:])
}

// IsLowerHex reports whether s is exactly n characters of lowercase hex. Upper case is refused, not
// folded: folding would give one salt two spellings, hence one seal two openings.
func IsLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// RedoJurySuffix is the suffix of the re-adjudication jury's anchor key (keeper/redo_committee.go
// writes `<jobId>__redo`). It is named here because the seal handlers derive the jury key from the
// message, and this package cannot import the keeper; a keeper test asserts that the two agree.
const RedoJurySuffix = "__redo"

// JuryKeyOf is the anchor key of the jury a vote names: `<jobId>` for the audit jury,
// `<jobId>__redo` for the re-adjudication jury. ok=false for the zero value or an unknown jury, which
// every handler refuses.
func JuryKeyOf(jobID string, jury JuryKind) (string, bool) {
	if jobID == "" {
		return "", false
	}
	switch jury {
	case JuryKind_JURY_KIND_AUDIT:
		return jobID, true
	case JuryKind_JURY_KIND_REDO:
		return jobID + RedoJurySuffix, true
	}
	return "", false
}

// VoteIsKnown reports whether a revealed vote is one of the four the chain reads. The zero value and
// any number outside the enum are refused.
func VoteIsKnown(v VerdictVote) bool {
	switch v {
	case VerdictVote_VERDICT_VOTE_INVALID, VerdictVote_VERDICT_VOTE_VALID,
		VerdictVote_VERDICT_VOTE_ABSTAIN, VerdictVote_VERDICT_VOTE_ABSTAIN_ANSWER:
		return true
	}
	return false
}

// VoteCounts reports whether a vote counts in the tally (valid or invalid). An abstention is an
// answer, so the seat is not billed, but it is not a vote.
func VoteCounts(v VerdictVote) bool {
	return v == VerdictVote_VERDICT_VOTE_INVALID || v == VerdictVote_VERDICT_VOTE_VALID
}
