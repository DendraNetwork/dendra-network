package seal

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// The proof of an answer is the salt of its hash on the chain (x/jobs/types/answer_hash.go), sealed for the requester
// beside the answer. With it the requester recomputes the hash and sees that the words are those the miner committed to.
// It says nothing of the model, nor of whether the answer is right.

// proofDomain keeps a proof from being read as an answer, and an answer as a proof: both have the same key.
const proofDomain = "dendra/answer-proof/v1"

// saltSize is the salt as the miner writes it, in small hexadecimal figures (reveal.PromptSalt).
const saltSize = 64

var (
	// ErrNoProof is an answer without a proof: the miner is older, or could not make one.
	ErrNoProof = errors.New("the answer came without a proof")
	// ErrProof is all a reader is told of a proof that does not open. It comes from a stranger.
	ErrProof = errors.New("the proof of the answer does not open")
)

// proofAAD is the domain, the job and the nonce of its prompt, each after its length.
func proofAAD(jobID string, promptNonce []byte) []byte {
	var aad []byte
	for _, part := range [][]byte{[]byte(proofDomain), []byte(jobID), promptNonce} {
		aad = append(binary.BigEndian.AppendUint64(aad, uint64(len(part))), part...)
	}
	return aad
}

func isSalt(s string) bool {
	return len(s) == saltSize && strings.Trim(s, "0123456789abcdef") == ""
}

// AnswerHash is x/jobs/types/answer_hash.go::AnswerHash for a program that is built without the modules of the chain. The
// public vectors of the chain hold the two together.
func AnswerHash(jobID, minerID, weightsHash, salt string, answer []byte) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte("dendra/answer-hash/v1"), []byte(jobID), []byte(minerID), []byte(weightsHash), []byte(salt), answer} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// IsAnswerHash says that a commit holds the hash of an answer, in the one form that the chain accepts.
func IsAnswerHash(s string) bool { return isSalt(s) } // both are a SHA-256 in small hexadecimal figures

// SealProof seals the salt of an answer hash with the session key of the request.
func SealProof(jobID string, key, promptNonce []byte, salt string) (Sealed, error) {
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return Sealed{}, err
	}
	return sealProof(jobID, key, promptNonce, nonce, salt)
}

func sealProof(jobID string, key, promptNonce, nonce []byte, salt string) (Sealed, error) {
	if !isSalt(salt) {
		return Sealed{}, fmt.Errorf("a salt is %d small hexadecimal figures", saltSize)
	}
	aead, err := AESGCM(key)
	if err != nil {
		return Sealed{}, err
	}
	return Sealed{Nonce: nonce, CT: aead.Seal(nil, nonce, []byte(salt), proofAAD(jobID, promptNonce))}, nil
}

// OpenProof gives back the salt, or ErrProof.
func OpenProof(jobID string, key, promptNonce []byte, proof Sealed) (string, error) {
	aead, err := AESGCM(key)
	if err != nil || len(proof.Nonce) != nonceSize {
		return "", ErrProof
	}
	salt, err := aead.Open(nil, proof.Nonce, proof.CT, proofAAD(jobID, promptNonce))
	if err != nil || !isSalt(string(salt)) {
		return "", ErrProof
	}
	return string(salt), nil
}

// Field is a sealed value as a result carries it.
func (s Sealed) Field() map[string]any {
	return map[string]any{"nonce": hex.EncodeToString(s.Nonce), "ct": hex.EncodeToString(s.CT)}
}

// ProofField reads the proof of a result. It never makes the result unreadable: a field that is doubled or that has
// another form is a proof that does not open, and the answer beside it is still delivered.
type ProofField struct {
	seen   int
	sealed Sealed // zero when the field has another form
}

// UnmarshalJSON is called once for each time the field is there.
func (p *ProofField) UnmarshalJSON(b []byte) error {
	p.seen++
	p.sealed = readSealed(b)
	return nil
}

// Open is OpenProof, or ErrNoProof when the result had no such field.
func (p ProofField) Open(jobID string, key, promptNonce []byte) (string, error) {
	switch p.seen {
	case 0:
		return "", ErrNoProof
	case 1:
		return OpenProof(jobID, key, promptNonce, p.sealed)
	}
	return "", ErrProof
}

// readSealed reads an object that holds two texts, "nonce" and "ct", once each, and nothing else.
func readSealed(b []byte) Sealed {
	dec := json.NewDecoder(bytes.NewReader(b))
	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return Sealed{}
	}
	parts := map[string][]byte{}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return Sealed{}
		}
		value, err := dec.Token()
		text, ok := value.(string)
		if err != nil || !ok || parts[name.(string)] != nil || name != "nonce" && name != "ct" {
			return Sealed{}
		}
		part, err := hex.DecodeString(text)
		if err != nil || len(part) == 0 {
			return Sealed{}
		}
		parts[name.(string)] = part
	}
	return Sealed{Nonce: parts["nonce"], CT: parts["ct"]}
}
