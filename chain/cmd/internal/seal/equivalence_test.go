package seal

// Equivalence of this package with the sealing the gateway had before it moved here (the gateway's
// own seal.go of the trunk at 83446be8, with its padding option and its stripping of a padded
// answer): the format on the wire did not change. The legacy functions below are that code, kept
// as the reference; the only change is that the ephemeral key and the nonce are given instead of
// drawn, so that the bytes can be compared.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
)

func legacyHKDFSha256Key(secret, info []byte) []byte {
	extract := hmac.New(sha256.New, make([]byte, sha256.Size))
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

func legacyAESGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

type legacySealed struct{ nonce, ct []byte }

type legacySubmission struct {
	clientEphPK  []byte
	sealedPrompt legacySealed
	clientCommit string
}

// legacySealPromptPadded is the gateway's sealPromptPadded of the trunk, the ephemeral key and the
// nonce given.
func legacySealPromptPadded(jobID string, minerPub []byte, prompt string, pad bool, eph *ecdh.PrivateKey, nonce []byte) (*legacySubmission, []byte, error) {
	if len(minerPub) != 32 {
		return nil, nil, fmt.Errorf("miner public key of %d bytes, 32 expected", len(minerPub))
	}
	curve := ecdh.X25519()
	peer, err := curve.NewPublicKey(minerPub)
	if err != nil {
		return nil, nil, fmt.Errorf("miner public key is not a valid X25519 point: %w", err)
	}
	shared, err := eph.ECDH(peer)
	if err != nil {
		return nil, nil, err
	}
	key := legacyHKDFSha256Key(shared, []byte(jobID))
	aead, err := legacyAESGCM(key)
	if err != nil {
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
	return &legacySubmission{
		clientEphPK:  eph.PublicKey().Bytes(),
		sealedPrompt: legacySealed{nonce: nonce, ct: ct},
		clientCommit: fmt.Sprintf("%x", digest),
	}, key, nil
}

// legacyOpenResult is the gateway's openResult of the trunk.
func legacyOpenResult(jobID string, key []byte, s legacySealed) (string, error) {
	aead, err := legacyAESGCM(key)
	if err != nil {
		return "", err
	}
	pt, err := aead.Open(nil, s.nonce, s.ct, []byte(jobID))
	if err != nil {
		return "", err
	}
	pt, err = pseudonym.Unpad(pt)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

func equivalencePrompts() map[string]string {
	return map[string]string{
		"empty":   "",
		"short":   "hi",
		"text":    "a question with non-ASCII text: naive caf\u00e9 \u4f60\u597d",
		"step":    strings.Repeat("a", 1024-pseudonym.HeaderLen),
		"over":    strings.Repeat("b", 1024-pseudonym.HeaderLen+1),
		"long":    strings.Repeat("a long question ", 400),
		"control": "line\nnext\ttab",
	}
}

func fixedKeys(t *testing.T, n int) (*ecdh.PrivateKey, *ecdh.PrivateKey, []byte) {
	t.Helper()
	curve := ecdh.X25519()
	miner, err := curve.NewPrivateKey(bytes.Repeat([]byte{byte(0x10 + n)}, 32))
	if err != nil {
		t.Fatal(err)
	}
	eph, err := curve.NewPrivateKey(bytes.Repeat([]byte{byte(0x40 + n)}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return miner, eph, bytes.Repeat([]byte{byte(0x70 + n)}, 12)
}

// Same inputs, same bytes: the ephemeral key, the nonce, the ciphertext, the commitment and the
// session key, with and without the padding.
func TestSealIsTheGatewaysSealingByteForByte(t *testing.T) {
	n := 0
	for name, prompt := range equivalencePrompts() {
		for _, pad := range []bool{false, true} {
			n++
			miner, eph, nonce := fixedKeys(t, n)
			pub := miner.PublicKey().Bytes()
			old, oldKey, oerr := legacySealPromptPadded("job-1", pub, prompt, pad, eph, nonce)
			got, gotKey, gerr := sealWith("job-1", pub, eph, nonce, prompt, pad, OfferText)
			if oerr != nil || gerr != nil {
				t.Fatalf("%s pad=%v: legacy %v, new %v", name, pad, oerr, gerr)
			}
			if !bytes.Equal(old.clientEphPK, got.ClientEphPK) || !bytes.Equal(old.sealedPrompt.nonce, got.SealedPrompt.Nonce) ||
				!bytes.Equal(old.sealedPrompt.ct, got.SealedPrompt.CT) || old.clientCommit != got.ClientCommit || !bytes.Equal(oldKey, gotKey) {
				t.Fatalf("%s pad=%v: the sealed bytes differ from the gateway's (ct %d and %d bytes)", name, pad, len(old.sealedPrompt.ct), len(got.SealedPrompt.CT))
			}
			if pad && len(got.SealedPrompt.CT) != pseudonym.Step(len(prompt)+pseudonym.HeaderLen)+16 {
				t.Fatalf("%s: a padded ciphertext of %d bytes", name, len(got.SealedPrompt.CT))
			}
		}
	}
}

// Sealed by the gateway's path, opened by this package; sealed by this package (at random), opened by
// the gateway's path: the text is the same either way.
func TestSealedOnEitherSideOpensOnTheOther(t *testing.T) {
	n := 100
	for name, prompt := range equivalencePrompts() {
		for _, pad := range []bool{false, true} {
			n++
			miner, eph, nonce := fixedKeys(t, n%100)
			pub := miner.PublicKey().Bytes()
			old, oldKey, err := legacySealPromptPadded("job-2", pub, prompt, pad, eph, nonce)
			if err != nil {
				t.Fatal(err)
			}
			text, err := Open("job-2", oldKey, Sealed{Nonce: old.sealedPrompt.nonce, CT: old.sealedPrompt.ct})
			if err != nil || text != prompt {
				t.Fatalf("%s pad=%v: the gateway's seal opened here as %q, %v", name, pad, text, err)
			}
			sub, key, err := PromptPadded("job-2", pub, prompt, pad)
			if err != nil {
				t.Fatal(err)
			}
			text, err = legacyOpenResult("job-2", key, legacySealed{nonce: sub.SealedPrompt.Nonce, ct: sub.SealedPrompt.CT})
			if err != nil || text != prompt {
				t.Fatalf("%s pad=%v: the seal of this package opened by the gateway's path as %q, %v", name, pad, text, err)
			}
			// the miner side of the key agreement, with the miner's own key
			minerKey := minerSession(t, miner, sub.ClientEphPK, "job-2")
			if !bytes.Equal(minerKey, key) {
				t.Fatalf("%s pad=%v: the miner derives another session key", name, pad)
			}
		}
	}
}

// Answers: the same plaintexts, framed or not, sealed under one key, are read alike by the gateway's
// path and by this one, and a frame that is not well formed is refused by both.
func TestAnswersAreReadAlikeByBothPaths(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	aead, err := AESGCM(key)
	if err != nil {
		t.Fatal(err)
	}
	frame := func(payload string) []byte {
		b, err := pseudonym.Pad([]byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	bad := frame("the answer")
	bad[len(bad)-1] = 1                          // a byte in the padding is a second channel
	short := []byte{0xd7, 0x01, 0, 0, 0, 9, 'x'} // a frame whose length field overruns it
	cases := map[string][]byte{
		"plain":     []byte("the answer"),
		"framed":    frame("the answer"),
		"framed-0":  frame(""),
		"bad-pad":   bad,
		"overrun":   short,
		"one-byte":  {0xd7},
		"empty":     {},
		"magic-txt": []byte("\xd7\x01 text"),
	}
	i := byte(0)
	for name, plain := range cases {
		i++
		nonce := bytes.Repeat([]byte{i}, 12)
		ct := aead.Seal(nil, nonce, plain, []byte("job-3"))
		want, werr := legacyOpenResult("job-3", key, legacySealed{nonce: nonce, ct: ct})
		got, gerr := Open("job-3", key, Sealed{Nonce: nonce, CT: ct})
		if (werr == nil) != (gerr == nil) || want != got {
			t.Fatalf("%s: gateway %q %v, here %q %v", name, want, werr, got, gerr)
		}
	}
	for _, name := range []string{"bad-pad", "overrun", "magic-txt"} {
		nonce := bytes.Repeat([]byte{99}, 12)
		ct := aead.Seal(nil, nonce, cases[name], []byte("job-3"))
		if _, err := Open("job-3", key, Sealed{Nonce: nonce, CT: ct}); err == nil {
			t.Errorf("%s: a malformed frame was read as an answer", name)
		}
	}
	if got, err := Open("job-3", key, sealedOf(aead, frame("kept"))); err != nil || got != "kept" {
		t.Errorf("a framed answer was not stripped: %q %v", got, err)
	}
}

func sealedOf(aead cipher.AEAD, plain []byte) Sealed {
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	return Sealed{Nonce: nonce, CT: aead.Seal(nil, nonce, plain, []byte("job-3"))}
}
