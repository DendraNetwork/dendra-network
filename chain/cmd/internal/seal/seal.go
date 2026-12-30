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
	return PromptOffering(jobID, minerPub, prompt, pad, OfferText)
}

// PromptOffering is PromptPadded with another offer than text alone: OfferSearch or OfferSearchAny
// lets the miner search, and says that the requester opens the answer with OpenAnswerForm.
func PromptOffering(jobID string, minerPub []byte, prompt string, pad bool, offer Offer) (*Submission, []byte, error) {
	if offerLabels[offer] == "" {
		return nil, nil, fmt.Errorf("offer %d does not exist", offer)
	}
	if len(minerPub) != 32 {
		return nil, nil, fmt.Errorf("miner public key of %d bytes, 32 expected", len(minerPub))
	}
	eph, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	return sealWith(jobID, minerPub, eph, nil, prompt, pad, offer)
}

// PromptOffering supplies a fresh ephemeral key for each call: the offer nonce depends only on
// the resulting session key. Legacy wire vectors supply their nonce explicitly.
func sealWith(jobID string, minerPub []byte, eph *ecdh.PrivateKey, nonce []byte, prompt string, pad bool, offer Offer) (*Submission, []byte, error) {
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
		nonce = offerNonce(key, offer)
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

// Offer is the form of answer a requester says it can read. It is hidden in the nonce of the prompt,
// so the relay can neither read it nor forge it, and the miner reads it with OfferOf. An older miner
// takes the nonce of an offer it does not know for a random one and answers with text.
type Offer byte

const (
	// OfferNone is a nonce that holds no offer: a client older than the offers, or another key.
	OfferNone Offer = iota
	// OfferText is what every request offers unless it asks otherwise.
	OfferText
	// OfferSearch accepts an envelope (package websearch) and lets the miner search open sources only.
	OfferSearch
	// OfferSearchAny accepts an envelope and lets the miner use any search it has.
	OfferSearchAny
)

// Envelope says that the requester can read an envelope, so that the miner may search.
func (o Offer) Envelope() bool { return o == OfferSearch || o == OfferSearchAny }

var offerLabels = map[Offer]string{
	OfferText:      "dendra/accept-answer/v1",
	OfferSearch:    "dendra/accept-answer/v2",
	OfferSearchAny: "dendra/accept-answer/v2-any",
}

// offerNonce advertises an offer in the authenticated prompt. Each prompt has a
// fresh ephemeral key. A legacy miner accepts this nonce just like its old random nonce.
// A random legacy nonce matches an offer with probability 2^-96.
func offerNonce(key []byte, offer Offer) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(offerLabels[offer]))
	return mac.Sum(nil)[:nonceSize]
}

// OfferOf reads the offer of a request from its session key and the nonce of its prompt. It says
// nothing of the key: a juror who is handed one first opens the prompt with it (Open), which proves
// that it is the key of that request.
func OfferOf(key, promptNonce []byte) Offer {
	for offer := range offerLabels {
		if hmac.Equal(promptNonce, offerNonce(key, offer)) {
			return offer
		}
	}
	return OfferNone
}

// Form is how an answer was sealed, whatever its bytes look like. Zero is no answer.
type Form byte

const (
	FormText Form = iota + 1
	FormEnvelope
)

var (
	// ErrNotOffered is an envelope for a request that did not offer to read one.
	ErrNotOffered = errors.New("the request did not offer to read an envelope")
	// ErrEnvelope is an envelope given to a reader of plain text.
	ErrEnvelope = errors.New("the answer is an envelope, not text")
)

// AnswerAAD selects the domain of a text answer, as offered by the authenticated prompt. Its
// fixed-width nonce identifies the session and delimits the end of the variable-length job id.
func AnswerAAD(jobID string, key, promptNonce []byte) []byte {
	if hmac.Equal(promptNonce, offerNonce(key, OfferText)) {
		return answerAADv1(jobID, promptNonce)
	}
	return []byte(jobID)
}

// EnvelopeAAD is the domain of an envelope. It is refused when the prompt did not offer to read one.
func EnvelopeAAD(jobID string, key, promptNonce []byte) ([]byte, error) {
	if !OfferOf(key, promptNonce).Envelope() {
		return nil, ErrNotOffered
	}
	return answerAADv2(jobID, promptNonce), nil
}

func answerAADv1(jobID string, promptNonce []byte) []byte {
	return append([]byte("dendra/answer/v1\x00"+jobID), promptNonce...)
}

func answerAADv2(jobID string, promptNonce []byte) []byte {
	return append([]byte("dendra/answer/v2\x00"+jobID), promptNonce...)
}

// RefusalAAD is the domain of the notice that a miner leaves instead of an answer when its content check refuses the
// question or the answer. The notice is an empty text: it says nothing more, and only the session can make one.
func RefusalAAD(jobID string, promptNonce []byte) []byte {
	return append([]byte("dendra/refusal/v1\x00"+jobID), promptNonce...)
}

// OpenRefusal says whether a result is that notice. No answer opens as one, and no notice opens as an answer.
func OpenRefusal(jobID string, key, promptNonce []byte, result Sealed) bool {
	aead, err := AESGCM(key)
	if err != nil || len(promptNonce) != nonceSize || len(result.Nonce) != aead.NonceSize() {
		return false
	}
	text, err := aead.Open(nil, result.Nonce, result.CT, RefusalAAD(jobID, promptNonce))
	return err == nil && len(text) == 0
}

// OpenAnswer authenticates the result of the original request before reading its padding frame.
// It reads text only: a requester that offered a search uses OpenAnswerForm.
func OpenAnswer(jobID string, key, promptNonce []byte, answer Sealed) (string, error) {
	text, form, err := OpenAnswerForm(jobID, key, promptNonce, answer)
	if err != nil {
		return "", err
	}
	if form != FormText {
		return "", ErrEnvelope
	}
	return text, nil
}

// OpenAnswerForm is OpenAnswer for a requester that may have offered a search. FormEnvelope comes
// back only when it did; the text is then what websearch.ReadEnvelope reads. FormText is shown as it
// is, even when it looks like an envelope.
func OpenAnswerForm(jobID string, key, promptNonce []byte, answer Sealed) (string, Form, error) {
	aead, err := AESGCM(key)
	if err != nil {
		return "", 0, err
	}
	pt, form, err := OpenAnswerBytes(aead, jobID, promptNonce, answer)
	if err != nil {
		return "", 0, err
	}
	if form == FormEnvelope && !OfferOf(key, promptNonce).Envelope() {
		return "", 0, ErrNotOffered
	}
	text, err := unpad(pt)
	if err != nil {
		return "", 0, err
	}
	return text, form, nil
}

// OpenAnswerBytes also serves the reveal worker, which needs the original answer bytes. It says
// which form it opened and not whether the request offered it: that takes the key (OfferOf).
// Old miners answer in the prompt domain even when the requester advertised another one.
func OpenAnswerBytes(aead cipher.AEAD, jobID string, promptNonce []byte, answer Sealed) ([]byte, Form, error) {
	if len(promptNonce) == 0 {
		return nil, 0, errors.New("the nonce of the prompt is unknown: an answer cannot be told from the prompt")
	}
	if bytes.Equal(answer.Nonce, promptNonce) {
		return nil, 0, ErrReflected
	}
	if aead.NonceSize() != nonceSize {
		return nil, 0, fmt.Errorf("answer cipher expects a %d-byte nonce, the protocol requires %d", aead.NonceSize(), nonceSize)
	}
	if len(answer.Nonce) != aead.NonceSize() {
		return nil, 0, fmt.Errorf("nonce of %d bytes, %d expected", len(answer.Nonce), aead.NonceSize())
	}
	if len(promptNonce) == nonceSize {
		if pt, err := aead.Open(nil, answer.Nonce, answer.CT, answerAADv1(jobID, promptNonce)); err == nil {
			return pt, FormText, nil
		}
		if pt, err := aead.Open(nil, answer.Nonce, answer.CT, answerAADv2(jobID, promptNonce)); err == nil {
			return pt, FormEnvelope, nil
		}
	}
	pt, err := aead.Open(nil, answer.Nonce, answer.CT, []byte(jobID))
	if err != nil {
		return nil, 0, err
	}
	return pt, FormText, nil
}
