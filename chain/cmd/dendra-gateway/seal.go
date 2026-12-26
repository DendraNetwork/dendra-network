package main

import (
	"crypto/cipher"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// Sealing of a request for one miner, and the opening of the miner's answer. The scheme lives in
// cmd/internal/seal, shared with the device client; this file keeps the gateway's own names over
// it (see that package for the key agreement and for the padding frame).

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

// hkdfSha256Key derives a 32-byte key per RFC 5869 with an empty salt; the test file pins it
// against the published vector.
func hkdfSha256Key(secret, info []byte) []byte { return seal.HKDFSHA256Key(secret, info) }

func aesGCM(key []byte) (cipher.AEAD, error) { return seal.AESGCM(key) }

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
	return sealPromptOffering(jobID, minerPub, prompt, pad, seal.OfferText)
}

// sealPromptOffering is sealPromptPadded with an offer to read an envelope (search_answer.go).
func sealPromptOffering(jobID string, minerPub []byte, prompt string, pad bool, offer seal.Offer) (*sealedSubmission, []byte, error) {
	sub, key, err := seal.PromptOffering(jobID, minerPub, prompt, pad, offer)
	if err != nil {
		return nil, nil, err
	}
	return &sealedSubmission{
		clientEphPK:  sub.ClientEphPK,
		sealedPrompt: sealed{nonce: sub.SealedPrompt.Nonce, ct: sub.SealedPrompt.CT},
		clientCommit: sub.ClientCommit,
	}, key, nil
}

// openResult opens one sealed answer with the session key of its job. The nonce of the prompt it
// answers is required: an answer that reuses it is the prompt handed back by the relay. An answer
// the miner padded (the same frame as the prompt's) is stripped, and an unpadded one, which is
// every answer of a miner that does not pad yet, comes back as it is.
func openResult(jobID string, key, promptNonce []byte, s sealed) (string, error) {
	return seal.OpenAnswer(jobID, key, promptNonce, seal.Sealed{Nonce: s.nonce, CT: s.ct})
}

func (sub *submission) openResult(member string, result sealed) (string, error) {
	if sub.fromV105 {
		return seal.Open(sub.jid, sub.keys[member], seal.Sealed{Nonce: result.nonce, CT: result.ct})
	}
	return openResult(sub.jid, sub.keys[member], sub.promptNonce[member], result)
}

// openAnswer is openResult for a prompt that may have offered a search: ask then keeps the envelope and gives its answer.
func (sub *submission) openAnswer(ask *searchAsk, member string, result sealed) (string, error) {
	if !sub.offer.Envelope() {
		return sub.openResult(member, result)
	}
	text, form, err := seal.OpenAnswerForm(sub.jid, sub.keys[member], sub.promptNonce[member], seal.Sealed{Nonce: result.nonce, CT: result.ct})
	if err != nil {
		return "", err
	}
	return ask.read(member, text, form), nil
}
