package types

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

// The answer hash (F15). A primary commit binds the exact bytes of the answer its miner commits to, so that a juror
// can tell an answer revealed to it later from the one committed. The embedding in `result_commit` cannot: a reveal
// edited by one digit stays above the juror's identity cosine. The commit and the reveal both come from the miner:
// the hash proves that the reveal is the answer committed, not that it is the answer the client received. The client
// checks its own answer against it, with the salt that the miner may seal beside that answer.
//
// The hash is SHA-256, written in lowercase hex, over six parts in this order, each preceded by its length as 8
// big-endian bytes: AnswerHashDomain, jobID, minerID, weightsHash, salt, answer.
//
//   - jobID is the bare job id, minerID the miner of the commit key `<jobID>__<minerID>`;
//   - weightsHash is exactly the string the same commit sends in `weights_hash`, empty when it sends none;
//   - salt is the salt of the prompt commitment the miner derives from its reveal key and the job
//     (`cmd/dendra-miner/internal/reveal/seal.go::PromptSalt`), revealed to the jurors, in the sealed reveal
//     (`psalt`), and to the client, sealed beside its answer (`cmd/internal/seal/proof.go::SealProof`), and to
//     nobody else: without it an observer cannot confirm a guessed answer from this hash. The embedding the same
//     commit carries in `result_commit` still can, by its cosine with the embedding of a guess, as long as the
//     chain stores it;
//   - answer is the bytes of the answer, unchanged.
//
// The length prefixes leave no two ways to cut one stream into the six parts; a separator would (the kit's digest
// joins its parts with "|", which an answer may contain). The domain keeps this hash apart from every other digest
// of the same salt. The public vectors are x/jobs/types/testdata/answer_hash_vectors.json.
const AnswerHashDomain = "dendra/answer-hash/v1"

// AnswerHashLen is the length of an answer hash as a commit carries it: a SHA-256 in hex.
const AnswerHashLen = 2 * sha256.Size

// AnswerHash is the answer hash of one answer (see above).
func AnswerHash(jobID, minerID, weightsHash, salt string, answer []byte) string {
	h := sha256.New()
	var n [8]byte
	part := func(b []byte) {
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	part([]byte(AnswerHashDomain))
	part([]byte(jobID))
	part([]byte(minerID))
	part([]byte(weightsHash))
	part([]byte(salt))
	part(answer)
	return hex.EncodeToString(h.Sum(nil))
}

// IsAnswerHash reports whether s has the form of an answer hash: exactly AnswerHashLen lowercase hex digits. One
// form only, so that one answer has one spelling on the chain and a juror compares strings as they are.
func IsAnswerHash(s string) bool {
	if len(s) != AnswerHashLen {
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
