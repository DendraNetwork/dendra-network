package types

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
)

// The embedding hash (G154). A primary commit anchors in `result_commit` the hash of the embedding of its answer,
// never the embedding itself: a public embedding confirms a guessed answer by its cosine with the embedding of the
// guess, without the salt. The chain never opens the hash and computes no cosine; the jurors judge the answer the
// sealed reveal gives them, bound to the commit byte for byte by `answer_hash` (answer_hash.go::AnswerHash).
//
// The hash is SHA-256, written in lowercase hex, over six parts in this order, each preceded by its length as 8
// big-endian bytes: EmbeddingHashDomain, jobID, minerID, weightsHash, salt, embedding. The parts are those of
// AnswerHash, with the same salt (`cmd/dendra-miner/internal/reveal/seal.go::PromptSalt`), and the embedding in its
// canonical text: the decimal integers of the vector joined by "," with no space, as the kit committed it until G154.
// The domain keeps it apart from the answer hash of the same job, miner and salt. The public vectors are
// x/jobs/types/testdata/embedding_hash_vectors.json.
const EmbeddingHashDomain = "dendra/embedding-hash/v1"

// EmbeddingHash is the embedding hash of one embedding in its canonical text (see above).
func EmbeddingHash(jobID, minerID, weightsHash, salt, embedding string) string {
	h := sha256.New()
	var n [8]byte
	part := func(b []byte) {
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	part([]byte(EmbeddingHashDomain))
	part([]byte(jobID))
	part([]byte(minerID))
	part([]byte(weightsHash))
	part([]byte(salt))
	part([]byte(embedding))
	return hex.EncodeToString(h.Sum(nil))
}
