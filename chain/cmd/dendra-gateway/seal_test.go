package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// The sealing layer is pinned against published vectors where published vectors exist, and
// against its own definitions where the values are random by construction.

// Test_hkdf_matches_the_published_vector pins the derivation against RFC 5869, test case 3:
// the case with no salt and no info, whose extraction the specification defines over a salt
// of hash-size zeros, exactly the call the sealing makes. The first 32 bytes of the published
// `OKM` are what a 32-byte derivation must produce.
func Test_hkdf_matches_the_published_vector(t *testing.T) {
	ikm := bytes.Repeat([]byte{0x0b}, 22)
	got := hex.EncodeToString(hkdfSha256Key(ikm, nil))
	const want = "8da4e775a563c18f715f802a063c5a31b8a11f5c5ee1879ec3454e5f3c738d2d"
	if got != want {
		t.Errorf("hkdfSha256Key with an empty salt and info = %s, want %s", got, want)
	}
}

// Test_x25519_agreement_matches_the_published_vector pins the curve usage against RFC 7748
// section 6.1: Alice's key against Bob's key gives the published shared secret, whatever the
// side that computes it.
func Test_x25519_agreement_matches_the_published_vector(t *testing.T) {
	curve := ecdh.X25519()
	aliceSk, err := curve.NewPrivateKey(mustHex(t,
		"77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a"))
	if err != nil {
		t.Fatal(err)
	}
	bobSk, err := curve.NewPrivateKey(mustHex(t,
		"5dab087e624a8a4b79e17f8b83800ee66f3bb1292618b6fd1c2f8b27ff88e0eb"))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := aliceSk.ECDH(bobSk.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(shared); got != "4a5d9d5ba4ce2de1728e3bf480350f25e07e21c947d19e3376f09b3c1e161742" {
		t.Errorf("shared secret = %s, want the RFC 7748 value", got)
	}
	if got := hex.EncodeToString(aliceSk.PublicKey().Bytes()); got != "8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a" {
		t.Errorf("alice public = %s, want the RFC 7748 value", got)
	}
}

// Test_seal_and_open_round_trip seals a prompt to one miner key and opens it back: the text
// survives, the commitment is the hash of the sealed bytes, and a different job id (the
// associated data) refuses to open it.
func Test_seal_and_open_round_trip(t *testing.T) {
	curve := ecdh.X25519()
	miner, err := curve.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	sub, key, err := sealPrompt("job1", miner.PublicKey().Bytes(), "a sealed prompt")
	if err != nil {
		t.Fatal(err)
	}
	if len(sub.clientEphPK) != 32 {
		t.Errorf("ephemeral public key of %d bytes, want 32", len(sub.clientEphPK))
	}
	digest := sha256.Sum256(append(append([]byte{}, sub.sealedPrompt.nonce...), sub.sealedPrompt.ct...))
	if sub.clientCommit != hex.EncodeToString(digest[:]) {
		t.Errorf("commit %s is not the hash of nonce and ciphertext", sub.clientCommit)
	}
	text, err := openResult("job1", key, sub.sealedPrompt)
	if err != nil {
		t.Fatalf("openResult with the session key: %v", err)
	}
	if text != "a sealed prompt" {
		t.Errorf("opened %q, want the prompt", text)
	}
	if _, err := openResult("job2", key, sub.sealedPrompt); err == nil {
		t.Error("a sealed prompt opened under another job id: the associated data binds nothing")
	}
	if _, _, err := sealPrompt("job1", make([]byte, 31), "x"); err == nil {
		t.Error("a miner key of 31 bytes must be refused")
	}
}

// Test_canonical_relay_message_shape rebuilds the wire form by hand: length prefixes of the
// domain, the kind, the key and the miner id, then the digest of the body, then the height in
// big-endian. A different body must give a different message: that is the anti-malleability
// property the format exists for.
func Test_canonical_relay_message_shape(t *testing.T) {
	body := []byte(`{"x":1}`)
	msg := canonicalRelayMessage("req", "job1__m1", body, "m1", 7)
	lp := func(s string) []byte {
		out := []byte{0, 0, 0, byte(len(s))}
		return append(out, s...)
	}
	want := lp("dendra/relay-write/v1")
	want = append(want, lp("req")...)
	want = append(want, lp("job1__m1")...)
	want = append(want, lp("m1")...)
	digest := sha256.Sum256(body)
	want = append(want, digest[:]...)
	want = append(want, 0, 0, 0, 0, 0, 0, 0, 7)
	if !bytes.Equal(msg, want) {
		t.Errorf("canonical message = %x, want %x", msg, want)
	}
	other := canonicalRelayMessage("req", "job1__m1", []byte(`{"x":2}`), "m1", 7)
	if bytes.Equal(msg, other) {
		t.Error("two bodies gave the same signed message")
	}
	// The field boundary: kind and key of different split must not collide.
	a := canonicalRelayMessage("a|b", "c", body, "m", 1)
	b := canonicalRelayMessage("a", "b|c", body, "m", 1)
	if bytes.Equal(a, b) {
		t.Error("a length prefix collapsed two field splits into one message")
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("bad hex constant: %v", err)
	}
	return b
}
