package seal

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

// The vector is RFC 5869 test case 3 (no salt, no info): the call the sealing makes.
func TestHKDFMatchesThePublishedVector(t *testing.T) {
	got := hex.EncodeToString(HKDFSHA256Key(bytes.Repeat([]byte{0x0b}, 22), nil))
	const want = "8da4e775a563c18f715f802a063c5a31b8a11f5c5ee1879ec3454e5f3c738d2d"
	if got != want {
		t.Fatalf("HKDFSHA256Key = %s, want %s", got, want)
	}
}

// minerSession is what a miner does with a request: the same agreement from its own side.
func minerSession(t *testing.T, minerSk *ecdh.PrivateKey, ephPK []byte, jobID string) []byte {
	t.Helper()
	peer, err := ecdh.X25519().NewPublicKey(ephPK)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := minerSk.ECDH(peer)
	if err != nil {
		t.Fatal(err)
	}
	return HKDFSHA256Key(shared, []byte(jobID))
}

func TestPromptRoundTripBetweenClientAndMiner(t *testing.T) {
	minerSk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sub, key, err := Prompt("job1", minerSk.PublicKey().Bytes(), "a sealed prompt")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(append(append([]byte{}, sub.SealedPrompt.Nonce...), sub.SealedPrompt.CT...))
	if sub.ClientCommit != hex.EncodeToString(digest[:]) {
		t.Fatalf("commit %s is not the hash of nonce and ciphertext", sub.ClientCommit)
	}
	// The miner, holding only its private key and the ephemeral public one, opens the prompt.
	minerKey := minerSession(t, minerSk, sub.ClientEphPK, "job1")
	if !bytes.Equal(minerKey, key) {
		t.Fatal("the two sides did not derive the same session key")
	}
	got, err := Open("job1", minerKey, sub.SealedPrompt)
	if err != nil || got != "a sealed prompt" {
		t.Fatalf("miner open = %q, %v", got, err)
	}
	if _, err := Open("job2", key, sub.SealedPrompt); err == nil {
		t.Fatal("a ciphertext opened under another job id: the job id is not the associated data")
	}
	other := bytes.Repeat([]byte{7}, 32)
	if _, err := Open("job1", other, sub.SealedPrompt); err == nil {
		t.Fatal("a ciphertext opened under another key")
	}
}

// A hostile relay chooses the nonce it returns: the wrong length must be an error, never the
// panic crypto/cipher raises.
func TestOpenRefusesANonceOfTheWrongLength(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	for _, n := range []int{0, 11, 13, 24} {
		if _, err := Open("job1", key, Sealed{Nonce: make([]byte, n), CT: make([]byte, 40)}); err == nil {
			t.Fatalf("nonce of %d bytes accepted", n)
		}
	}
}

func TestPromptRefusesAShortOrInvalidMinerKey(t *testing.T) {
	if _, _, err := Prompt("job1", make([]byte, 31), "x"); err == nil {
		t.Fatal("a 31-byte key was accepted")
	}
	// The all-zero public key is a low-order point: the agreement must fail, not yield a key.
	if _, _, err := Prompt("job1", make([]byte, 32), "x"); err == nil {
		t.Fatal("a low-order point was accepted")
	}
}

// Two seals of one prompt never share an ephemeral key or a nonce (forward secrecy, no reuse).
func TestEveryPromptSealIsFresh(t *testing.T) {
	minerSk, _ := ecdh.X25519().GenerateKey(rand.Reader)
	a, ka, err := Prompt("job1", minerSk.PublicKey().Bytes(), "same")
	if err != nil {
		t.Fatal(err)
	}
	b, kb, err := Prompt("job1", minerSk.PublicKey().Bytes(), "same")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(a.ClientEphPK, b.ClientEphPK) || bytes.Equal(a.SealedPrompt.Nonce, b.SealedPrompt.Nonce) || bytes.Equal(ka, kb) {
		t.Fatal("two seals share an ephemeral key, a nonce or a session key")
	}
}

// A relay that hands the deposited prompt back as the result must not be read as the miner's answer:
// the prompt and the answer are sealed under one key and one associated data.
func TestOpenAnswerRefusesThePromptHandedBack(t *testing.T) {
	miner, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sub, key, err := Prompt("job1", miner.PublicKey().Bytes(), "my private question 42")
	if err != nil {
		t.Fatal(err)
	}
	// the control: Open alone reads the reflected prompt as if it were an answer
	if got, err := Open("job1", key, sub.SealedPrompt); err != nil || got != "my private question 42" {
		t.Fatalf("the premise of the attack does not hold: %q %v", got, err)
	}
	if got, err := OpenAnswer("job1", key, sub.SealedPrompt.Nonce, sub.SealedPrompt); !errors.Is(err, ErrReflected) || got != "" {
		t.Fatalf("the reflected prompt was taken as an answer: %q, %v", got, err)
	}
	// an honest answer, sealed by the miner under the same key and job with its own nonce, opens
	aead, _ := AESGCM(key)
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	ans := Sealed{Nonce: nonce, CT: aead.Seal(nil, nonce, []byte("four"), []byte("job1"))}
	if got, err := OpenAnswer("job1", key, sub.SealedPrompt.Nonce, ans); err != nil || got != "four" {
		t.Fatalf("an honest answer was refused: %q, %v", got, err)
	}
	// with no nonce for the prompt nothing can be told apart: refused, never defaulted
	if _, err := OpenAnswer("job1", key, nil, ans); err == nil {
		t.Fatal("an answer was opened without the prompt's nonce")
	}
}
