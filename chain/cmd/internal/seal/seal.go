// Package seal is the sealing of a request for one miner and the opening of the miner's answer,
// shared by every client of the network (the gateway and the device client), so that two copies
// of the key agreement cannot drift apart.
//
// One ephemeral X25519 key per prompt seal (forward secrecy), an ECDH with the miner's on-chain
// encryption key, a session key derived with HKDF-SHA256 (info = the job id), and AES-256-GCM
// with the job id as associated data for the prompt. The requester keeps the session key to open the
// answer; nothing but ciphertext ever reaches the relay.
package seal

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
)

// Sealed is one AES-256-GCM ciphertext with its nonce.
type Sealed struct {
	Nonce []byte // 12 bytes
	CT    []byte // ciphertext plus the GCM tag
}

// Submission is what a deposit to the relay carries; the session key is returned apart, for the
// caller to keep.
type Submission struct {
	ClientEphPK  []byte // 32 bytes, raw X25519 public key
	SealedPrompt Sealed
	ClientCommit string // hash of the encrypted request
}

// HKDFSHA256Key derives a 32-byte key per RFC 5869 with an empty salt, which the specification
// defines as a salt of hash-size zeros. Written with the standard library so the key agreement
// pulls no extra module; the gateway's test pins it against the published vector.
func HKDFSHA256Key(secret, info []byte) []byte {
	extract := hmac.New(sha256.New, make([]byte, sha256.Size)) // the zero salt of hash size
	extract.Write(secret)
	prk := extract.Sum(nil)
	out := make([]byte, 0, 32)
	var t []byte
	for i := byte(1); len(out) < 32; i++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(t)
		mac.Write(info)
		mac.Write([]byte{i})
		t = mac.Sum(nil)
		out = append(out, t...)
	}
	return out[:32]
}

// AESGCM is the AEAD of a 32-byte key.
func AESGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// nonceSize is the AES-GCM nonce, 12 bytes.
const nonceSize = 12

// Prompt seals the prompt to one miner and returns the submission and the session key. The plaintext
// is the prompt as it is; PromptPadded is the same with the option of the padding frame.
func Prompt(jobID string, minerPub []byte, prompt string) (*Submission, []byte, error) {
	return PromptPadded(jobID, minerPub, prompt, false)
}

// PromptPadded is Prompt with the option of padding the plaintext to the fixed ladder of sizes
// (pseudonym.Pad) first, so the ciphertext length names a step and not the prompt length. A miner
// must strip the frame (pseudonym.Unpad) before it reads the prompt: a miner that does not refuses
// the padded text as invalid UTF-8. The option is therefore off unless the caller knows that every
// miner of the committee strips. An error of the padding (a payload the frame cannot name) is
// returned, and nothing is sealed.
func PromptPadded(jobID string, minerPub []byte, prompt string, pad bool) (*Submission, []byte, error) {
	if len(minerPub) != 32 {
		return nil, nil, fmt.Errorf("miner public key of %d bytes, 32 expected", len(minerPub))
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	return sealWith(jobID, minerPub, eph, nil, prompt, pad)
}

// PromptPadded supplies a fresh ephemeral key for each call: the offer nonce depends only on
// the resulting session key. Legacy wire vectors supply their nonce explicitly.
func sealWith(jobID string, minerPub []byte, eph *ecdh.PrivateKey, nonce []byte, prompt string, pad bool) (*Submission, []byte, error) {
	peer, err := ecdh.X25519().NewPublicKey(minerPub)
	if err != nil {
		return nil, nil, fmt.Errorf("miner public key is not a valid X25519 point: %w", err)
	}
	shared, err := eph.ECDH(peer)
	if err != nil {
		return nil, nil, err
	}
	key := HKDFSHA256Key(shared, []byte(jobID))
	aead, err := AESGCM(key)
	if err != nil {
		return nil, nil, err
	}
	if nonce == nil {
		nonce = offerNonce(key)
	}
	plain := []byte(prompt)
	if pad {
		if plain, err = pseudonym.Pad(plain); err != nil {
			return nil, nil, err
		}
	}
	ct := aead.Seal(nil, nonce, plain, []byte(jobID))
	digest := sha256.Sum256(append(append([]byte{}, nonce...), ct...))
	return &Submission{
		ClientEphPK:  eph.PublicKey().Bytes(),
		SealedPrompt: Sealed{Nonce: nonce, CT: ct},
		ClientCommit: fmt.Sprintf("%x", digest),
	}, key, nil
}

// Open authenticates a prompt or legacy ciphertext in the job domain and strips its padding.
// Requesters use OpenAnswer to authenticate a result against the original prompt.
func Open(jobID string, key []byte, s Sealed) (string, error) {
	aead, err := AESGCM(key)
	if err != nil {
		return "", err
	}
	// Open panics on a nonce of another length: the nonce comes from the relay, which is hostile.
	if len(s.Nonce) != aead.NonceSize() {
		return "", fmt.Errorf("nonce of %d bytes, %d expected", len(s.Nonce), aead.NonceSize())
	}
	pt, err := aead.Open(nil, s.Nonce, s.CT, []byte(jobID))
	if err != nil {
		return "", err
	}
	return unpad(pt)
}

func unpad(pt []byte) (string, error) {
	pt, err := pseudonym.Unpad(pt)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// ErrReflected is an answer that carries the nonce of the prompt it answers.
var ErrReflected = errors.New("the answer reuses the prompt's nonce: it is the prompt handed back, not an answer")

// offerNonce advertises the answer domain in the authenticated prompt. Each prompt has a
// fresh ephemeral key. A legacy miner accepts this nonce just like its old random nonce.
// A random legacy nonce matches the offer with probability 2^-96.
func offerNonce(key []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("dendra/accept-answer/v1"))
	return mac.Sum(nil)[:nonceSize]
}

// AnswerAAD selects the answer domain offered by the authenticated prompt. Its fixed-width
// nonce identifies the session and delimits the end of the variable-length job id.
func AnswerAAD(jobID string, key, promptNonce []byte) []byte {
	if hmac.Equal(promptNonce, offerNonce(key)) {
		return answerAADv1(jobID, promptNonce)
	}
	return []byte(jobID)
}

func answerAADv1(jobID string, promptNonce []byte) []byte {
	return append([]byte("dendra/answer/v1\x00"+jobID), promptNonce...)
}

// OpenAnswer authenticates the result of the original request before reading its padding frame.
func OpenAnswer(jobID string, key, promptNonce []byte, answer Sealed) (string, error) {
	aead, err := AESGCM(key)
	if err != nil {
		return "", err
	}
	pt, err := OpenAnswerBytes(aead, jobID, promptNonce, answer)
	if err != nil {
		return "", err
	}
	return unpad(pt)
}

// OpenAnswerBytes also serves the reveal worker, which needs the original answer bytes.
// Old miners answer in the prompt domain even when the requester advertised the new one.
func OpenAnswerBytes(aead cipher.AEAD, jobID string, promptNonce []byte, answer Sealed) ([]byte, error) {
	if len(promptNonce) == 0 {
		return nil, errors.New("the nonce of the prompt is unknown: an answer cannot be told from the prompt")
	}
	if bytes.Equal(answer.Nonce, promptNonce) {
		return nil, ErrReflected
	}
	if aead.NonceSize() != nonceSize {
		return nil, fmt.Errorf("answer cipher expects a %d-byte nonce, the protocol requires %d", aead.NonceSize(), nonceSize)
	}
	if len(answer.Nonce) != aead.NonceSize() {
		return nil, fmt.Errorf("nonce of %d bytes, %d expected", len(answer.Nonce), aead.NonceSize())
	}
	if len(promptNonce) == nonceSize {
		pt, err := aead.Open(nil, answer.Nonce, answer.CT, answerAADv1(jobID, promptNonce))
		if err == nil {
			return pt, nil
		}
	}
	return aead.Open(nil, answer.Nonce, answer.CT, []byte(jobID))
}
