package main

// Translated from test_relay_canon.py: the injectivity of the canonical message is demonstrated,
// never argued. (1) the decoder returns the exact input over adversarial cases; (2) no collision
// over inputs built to be confusable, including the pair a separator-based encoding would merge;
// (3) every field enters the digest; (4) the domain separation; (5) named refusals; (6) the
// decoder refuses a truncated or extended message; (7) end to end: sign, verify, and bind to an
// operator address.

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
)

// roundTripCanon is check (1): decoder(encoder(x)) == x.
func roundTripCanon(t *testing.T, kind, key string, body []byte, mid string, h uint64) {
	t.Helper()
	message, err := canonicalMessage(kind, key, body, mid, h)
	if err != nil {
		t.Fatalf("canonical message refused: %v", err)
	}
	dom, gotKind, gotKey, gotMid, gotBodyDigest, gotH, err := decodeMessage(message)
	if err != nil {
		t.Fatalf("decoder refused its own message: %v", err)
	}
	wantBodyDigest := sha256.Sum256(body)
	if !bytes.Equal(dom, domain) || string(gotKind) != kind || string(gotKey) != key ||
		string(gotMid) != mid || !bytes.Equal(gotBodyDigest, wantBodyDigest[:]) || gotH != h {
		t.Fatalf("round trip changed the input")
	}
}

func TestRoundTripAdversarialInputs(t *testing.T) {
	// test_relay_canon.py (1): every case is one a weaker encoding would break. The unicode case
	// counts bytes, so a length prefix computed on characters would desynchronise here and nowhere
	// else.
	cases := []struct {
		name           string
		kind, key, mid string
		body           []byte
		h              uint64
	}{
		{"normal", "req", "job7__miner3", "miner3", []byte("payload"), 96437},
		{"everything empty", "", "", "", []byte{}, 0},
		{"confusable half 1", "a|b", "c", "m", []byte("x"), 1},
		{"confusable half 2", "a", "b|c", "m", []byte("x"), 1},
		{"wide", strings.Repeat("k", 300), strings.Repeat("K", 300), strings.Repeat("m", 300), bytes.Repeat([]byte{0}, 1000), 1<<64 - 1},
		{"multi-byte utf-8", "ünicode", "key__äccented", "mïner", []byte("unicode body €"), 42},
		{"control bytes", "\x00\xff", "\n\t", "\x00", []byte{0, 1, 2}, 7},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) { roundTripCanon(t, c.kind, c.key, c.body, c.mid, c.h) })
	}
}

func TestNoCollisionOverConfusableTriples(t *testing.T) {
	// test_relay_canon.py (2): every neighbouring triple digests differently.
	pieces := []string{"", "a", "b", "|", "a|", "|a", "a|b", "__", "a__b", "\x00", "0", "00"}
	seen := map[string]string{}
	for _, kind := range pieces {
		for _, key := range pieces {
			for _, mid := range pieces[:6] {
				message, err := canonicalMessage(kind, key, []byte("D"), mid, 5)
				if err != nil {
					t.Fatalf("canonical message refused: %v", err)
				}
				d := sha256.Sum256(message)
				dk := string(d[:])
				triple := kind + "/" + key + "/" + mid
				if other, ok := seen[dk]; ok && other != triple {
					t.Fatalf("collision between %s and %s", other, triple)
				}
				seen[dk] = triple
			}
		}
	}
	// The named case, isolated and explicit, with the relay's real separator too.
	d1, _, err1 := messageDigest("a|b", "c", []byte("x"), "m", 1)
	d2, _, err2 := messageDigest("a", "b|c", []byte("x"), "m", 1)
	if err1 != nil || err2 != nil || bytes.Equal(d1, d2) {
		t.Fatalf("the confusable pair produced one digest")
	}
	d3, _, _ := messageDigest("a__b", "c", []byte("x"), "m", 1)
	d4, _, _ := messageDigest("a", "b__c", []byte("x"), "m", 1)
	if bytes.Equal(d3, d4) {
		t.Fatalf("the __ confusable pair produced one digest")
	}
}

func TestEveryFieldEntersTheDigest(t *testing.T) {
	// test_relay_canon.py (3): a single change changes the digest.
	kind, key, body, mid, h := "req", "job7__miner3", []byte("charge"), "miner3", uint64(96437)
	base, _, _ := messageDigest(kind, key, body, mid, h)
	variants := []struct {
		name           string
		kind, key, mid string
		body           []byte
		h              uint64
	}{
		{"kind", "rep", key, mid, body, h},
		{"key", kind, "job7__miner4", mid, body, h},
		{"body (1 byte)", kind, key, mid, []byte("charge!"), h},
		{"miner_id", kind, key, "miner4", body, h},
		{"height (+1)", kind, key, mid, body, h + 1},
	}
	for _, v := range variants {
		d, _, err := messageDigest(v.kind, v.key, v.body, v.mid, v.h)
		if err != nil {
			t.Fatalf("%s: refused: %v", v.name, err)
		}
		if bytes.Equal(d, base) {
			t.Fatalf("%s changed and the digest did not", v.name)
		}
	}
}

func TestDomainSeparation(t *testing.T) {
	// test_relay_canon.py (4): the domain comes first, prefixed by its length, and carries a
	// version; the decoder returns it, it does not assume it.
	kind, key, mid, h := "req", "job7__miner3", "miner3", uint64(96437)
	message, err := canonicalMessage(kind, key, []byte("charge"), mid, h)
	if err != nil {
		t.Fatal(err)
	}
	prefix := make([]byte, 4)
	binary.BigEndian.PutUint32(prefix, uint32(len(domain)))
	if !bytes.HasPrefix(message, append(prefix, domain...)) {
		t.Fatalf("the domain does not open the message prefixed by its length")
	}
	if !strings.HasSuffix(string(domain), "/v1") {
		t.Fatalf("the domain carries no version")
	}
	dom, _, _, _, _, _, err := decodeMessage(message)
	if err != nil || !bytes.Equal(dom, domain) {
		t.Fatalf("the decoder does not return the domain")
	}
}

func TestCanonNamedRefusals(t *testing.T) {
	// test_relay_canon.py (5): malformed inputs are refused with a message, never accepted. A
	// height beyond U64 and a negative height cannot be typed in Go, so the U64 guard lives in the
	// function signature; the field ceiling is the refusal this test can reach.
	if _, err := canonicalMessage(strings.Repeat("k", maxField+1), "a", nil, "m", 1); err == nil {
		t.Fatalf("a field beyond the ceiling was accepted")
	}
	// The kind type is fixed by the signature: a non-string kind cannot reach the encoder.
	if _, err := canonicalMessage("k", "a", nil, "m", 1); err != nil {
		t.Fatalf("a normal message was refused: %v", err)
	}
}

func TestCanonDecoderRefusesBrokenMessages(t *testing.T) {
	// test_relay_canon.py (6): truncated, extended, empty and lying-length messages.
	kind, key, mid, h := "req", "job7__miner3", "miner3", uint64(96437)
	m, err := canonicalMessage(kind, key, []byte("charge"), mid, h)
	if err != nil {
		t.Fatal(err)
	}
	for name, mm := range map[string][]byte{
		"truncated by 1 byte": m[:len(m)-1],
		"extended by 1 byte":  append(append([]byte{}, m...), 0),
		"empty":               {},
		"lying length":        append([]byte{0xff, 0xff, 0xff, 0xff}, m...),
	} {
		if _, _, _, _, _, _, err := decodeMessage(mm); err == nil {
			t.Fatalf("%s was accepted by the decoder", name)
		}
	}
}

func TestCanonEndToEndSignatureAndBinding(t *testing.T) {
	// test_relay_canon.py (7): a real key signs the canonical message, the chain's verifier takes
	// it, the address binds, one changed body byte breaks the signature, and a foreign key stays a
	// foreign key.
	kind, key, mid, h := "req", "job7__miner3", "miner3", uint64(96437)
	priv := secp256k1.GenPrivKey()
	pub := priv.PubKey().Bytes()
	operator, err := addressFromPubkey(pub, "dendra")
	if err != nil {
		t.Fatal(err)
	}
	message, err := canonicalMessage(kind, key, []byte("charge"), mid, h)
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := priv.Sign(message)
	verifier := func(pub, msg, sig []byte) bool {
		return (&secp256k1.PubKey{Key: pub}).VerifySignature(msg, sig)
	}
	if !verifier(pub, message, sig) {
		t.Fatalf("the valid signature was refused over the canonical message")
	}
	if !addressMatchesPubkey(pub, operator) {
		t.Fatalf("the public key does not yield the operator address")
	}
	message2, err := canonicalMessage(kind, key, []byte("charge!"), mid, h)
	if err != nil {
		t.Fatal(err)
	}
	if verifier(pub, message2, sig) {
		t.Fatalf("a body changed and the signature still held")
	}
	other := secp256k1.GenPrivKey()
	otherPub := other.PubKey().Bytes()
	sigOther, _ := other.Sign(message)
	if !verifier(otherPub, message, sigOther) {
		t.Fatalf("the foreign signature does not verify on its own")
	}
	if addressMatchesPubkey(otherPub, operator) {
		t.Fatalf("a foreign key verified against the operator address: the binding, not the signature, must refuse")
	}
}
