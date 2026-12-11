package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"

	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
)

// Sealing of a request for one miner, and the opening of the miner's answer.
//
// One ephemeral X25519 key per job (forward secrecy), an ECDH with the miner's on-chain
// encryption key, a session key derived with HKDF-SHA256 (info = the job id), and
// AES-256-GCM with the job id as associated data. The session key stays on the gateway side
// and opens the answer; nothing but ciphertext ever reaches the relay.

// sealed is one AES-256-GCM ciphertext with its nonce.
type sealed struct {
	nonce []byte // 12 bytes
	ct    []byte // ciphertext plus the GCM tag
}

// submission is what a deposit to the relay carries, plus the session key the caller keeps.
type sealedSubmission struct {
	clientEphPK  []byte // 32 bytes, raw X25519 public key
	sealedPrompt sealed
	clientCommit string // hash of the encrypted request, the on-chain commitment
}

// hkdfSha256Key derives a 32-byte key per RFC 5869 with an empty salt, which the
// specification defines as a salt of hash-size zeros. Written with the standard library so
// the key agreement pulls no extra module; the test file pins it against the published vector.
func hkdfSha256Key(secret, info []byte) []byte {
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

func aesGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// sealPrompt seals the prompt to one miner and returns the submission and the session key.
func sealPrompt(jobID string, minerPub []byte, prompt string) (*sealedSubmission, []byte, error) {
	return sealPromptPadded(jobID, minerPub, prompt, false)
}

// sealPromptPadded is sealPrompt with the option of padding the plaintext to the fixed ladder of
// sizes (pseudonym.Pad) first, so the ciphertext length names a step and not the prompt length.
// A miner must strip the frame (pseudonym.Unpad) before it reads the prompt: a miner that does
// not, refuses the padded text as invalid UTF-8. The option is therefore off unless the operator
// sets DENDRA_SEAL_PAD=1 for a committee of miners known to strip.
func sealPromptPadded(jobID string, minerPub []byte, prompt string, pad bool) (*sealedSubmission, []byte, error) {
	if len(minerPub) != 32 {
		return nil, nil, fmt.Errorf("miner public key of %d bytes, 32 expected", len(minerPub))
	}
	curve := ecdh.X25519()
	eph, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	peer, err := curve.NewPublicKey(minerPub)
	if err != nil {
		return nil, nil, fmt.Errorf("miner public key is not a valid X25519 point: %w", err)
	}
	shared, err := eph.ECDH(peer)
	if err != nil {
		return nil, nil, err
	}
	key := hkdfSha256Key(shared, []byte(jobID))
	aead, err := aesGCM(key)
	if err != nil {
		return nil, nil, err
	}
	nonce := make([]byte, aead.NonceSize()) // 12 bytes for GCM
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	plain := []byte(prompt)
	if pad {
		if plain, err = pseudonym.Pad(plain); err != nil {
			return nil, nil, err
		}
	}
	ct := aead.Seal(nil, nonce, plain, []byte(jobID))
	digest := sha256.Sum256(append(append([]byte{}, nonce...), ct...))
	return &sealedSubmission{
		clientEphPK:  eph.PublicKey().Bytes(),
		sealedPrompt: sealed{nonce: nonce, ct: ct},
		clientCommit: fmt.Sprintf("%x", digest),
	}, key, nil
}

// openResult opens one sealed answer with the session key of its job.
func openResult(jobID string, key []byte, s sealed) (string, error) {
	aead, err := aesGCM(key)
	if err != nil {
		return "", err
	}
	pt, err := aead.Open(nil, s.nonce, s.ct, []byte(jobID))
	if err != nil {
		return "", err
	}
	// An answer the miner padded (the same frame as the prompt's) is stripped; an unpadded answer,
	// which is every answer of a miner that does not pad yet, comes back as it is.
	pt, err = pseudonym.Unpad(pt)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}
