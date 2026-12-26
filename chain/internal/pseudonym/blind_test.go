package pseudonym

import (
	"bytes"
	"math/big"
	"sync"
	"testing"
)

var (
	keyOnce sync.Once
	testKey *IssuerKey
	keyTwo  *IssuerKey
)

func issuer(t *testing.T) *IssuerKey {
	t.Helper()
	keyOnce.Do(func() {
		var err error
		if testKey, err = NewIssuerKey(DefaultKeyBits, 1, 1_000_000); err != nil {
			t.Fatal(err)
		}
		if keyTwo, err = NewIssuerKey(DefaultKeyBits, 1, 5_000_000); err != nil {
			t.Fatal(err)
		}
	})
	if testKey == nil || keyTwo == nil {
		t.Fatal("issuer keys unavailable")
	}
	return testKey
}

// buy runs the whole purchase and returns the token and the issuer's transcript.
func buy(t *testing.T, k *IssuerKey) (*Token, []byte, []byte) {
	t.Helper()
	pub := k.Public()
	pend, blinded, err := NewRequest(pub)
	if err != nil {
		t.Fatal(err)
	}
	blindSig, err := k.SignBlinded(blinded)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := pend.Finalize(pub, blindSig)
	if err != nil {
		t.Fatal(err)
	}
	return tok, blinded, blindSig
}

func TestBlindTokenRoundTrip(t *testing.T) {
	k := issuer(t)
	tok, _, _ := buy(t, k)
	if !k.Public().Verify(tok) {
		t.Fatal("a fresh token does not verify")
	}
}

// What the issuer saw (the blinded value and its own signature of it) must not let it find the
// token again: the first check an issuer would try, that a transcript's signature raised to e is the
// hash of the serial, matches none of them; and neither value equals what the token shows.
func TestIssuerTranscriptDoesNotLinkToTheToken(t *testing.T) {
	k := issuer(t)
	pub := k.Public()
	const n = 12
	type seen struct{ blinded, blindSig []byte }
	var transcript []seen
	var tokens []*Token
	for i := 0; i < n; i++ {
		tok, b, s := buy(t, k)
		tokens = append(tokens, tok)
		transcript = append(transcript, seen{b, s})
	}
	e := big.NewInt(int64(pub.E))
	for _, tok := range tokens {
		h := fdh(pub, tok.Serial)
		matches := 0
		for _, tr := range transcript {
			if new(big.Int).Exp(new(big.Int).SetBytes(tr.blindSig), e, pub.N).Cmp(h) == 0 {
				matches++
			}
			if bytes.Equal(tr.blindSig, tok.Sig) || bytes.Equal(tr.blinded, h.FillBytes(make([]byte, len(tr.blinded)))) {
				t.Fatal("the issuer's transcript holds the token's signature or the hash of its serial")
			}
		}
		if matches != 0 {
			t.Fatalf("%d transcript entries link to a token by the plain check", matches)
		}
	}
}

// Blinding is random: the same serial blinded twice gives two different values.
func TestBlindingIsRandomised(t *testing.T) {
	pub := issuer(t).Public()
	serial := bytes.Repeat([]byte{9}, serialLen)
	_, a, _ := newRequestFor(pub, serial)
	_, b, _ := newRequestFor(pub, serial)
	if bytes.Equal(a, b) {
		t.Fatal("two blindings of one serial are equal")
	}
}

func TestTokenForgeriesAreRefused(t *testing.T) {
	k := issuer(t)
	pub := k.Public()
	tok, _, _ := buy(t, k)

	bad := *tok
	bad.Serial = append([]byte(nil), tok.Serial...)
	bad.Serial[0] ^= 1
	if pub.Verify(&bad) {
		t.Error("a token with another serial verifies")
	}
	bad = *tok
	bad.Sig = append([]byte(nil), tok.Sig...)
	bad.Sig[len(bad.Sig)-1] ^= 1
	if pub.Verify(&bad) {
		t.Error("a token with an altered signature verifies")
	}
	// A signature out of range or zero.
	for name, sig := range map[string][]byte{
		"zero":       make([]byte, len(tok.Sig)),
		"modulus":    pub.N.FillBytes(make([]byte, len(tok.Sig))),
		"all ones":   bytes.Repeat([]byte{0xff}, len(tok.Sig)),
		"too short":  tok.Sig[1:],
		"empty":      nil,
		"one longer": append([]byte{0}, tok.Sig...),
	} {
		if pub.Verify(&Token{KeyID: tok.KeyID, Serial: tok.Serial, Sig: sig}) {
			t.Errorf("%s: accepted", name)
		}
	}
	if pub.Verify(&Token{KeyID: tok.KeyID, Serial: tok.Serial[1:], Sig: tok.Sig}) {
		t.Error("a short serial verifies")
	}
	// The label is part of the spent-set key: a token that verified under a different label would be
	// a second spend of the same serial.
	if pub.Verify(&Token{KeyID: "0000000000000000", Serial: tok.Serial, Sig: tok.Sig}) {
		t.Error("a token with another key label verifies: the spent set could be dodged by relabelling")
	}
	if pub.Verify(nil) {
		t.Error("nil verifies")
	}
	// A token of one value presented as another's: the key it names is not the key it is checked under.
	issuer(t)
	if keyTwo.Public().Verify(tok) {
		t.Error("a token of value 1 DNDR verifies under the 5 DNDR key")
	}
}

// The issuer refuses what is not a residue of its modulus.
func TestSignBlindedRefusesOutOfRange(t *testing.T) {
	k := issuer(t)
	n := k.Public().N
	for name, v := range map[string][]byte{
		"zero": {0}, "empty": nil, "modulus": n.Bytes(), "above": new(big.Int).Add(n, big.NewInt(5)).Bytes(),
	} {
		if _, err := k.SignBlinded(v); err != ErrBadBlind {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A signature the issuer got wrong is caught by the buyer before it holds a token it cannot spend.
func TestFinalizeCatchesAWrongIssuerAnswer(t *testing.T) {
	k := issuer(t)
	pub := k.Public()
	pend, blinded, _ := NewRequest(pub)
	other, _ := keyTwo.SignBlinded(blinded) // signed by another key
	if _, err := pend.Finalize(pub, other); err != ErrBadToken {
		t.Fatalf("an answer of another key: %v", err)
	}
	if _, err := pend.Finalize(pub, make([]byte, 256)); err != ErrBadToken {
		t.Fatalf("a zero answer: %v", err)
	}
}

func TestSpentSetRefusesASecondUse(t *testing.T) {
	k := issuer(t)
	tok, _, _ := buy(t, k)
	set := NewSpentSet()
	if err := set.Reserve(tok); err != nil {
		t.Fatal(err)
	}
	if err := set.Reserve(tok); err != ErrSpent {
		t.Fatalf("a second reservation while pending: %v", err)
	}
	set.Commit(tok)
	if err := set.Reserve(tok); err != ErrSpent {
		t.Fatalf("a reservation after commit: %v", err)
	}
	if set.Len() != 1 {
		t.Fatalf("len %d", set.Len())
	}
}

// Work that failed gives the token back: it is spendable again, once.
func TestSpentSetReleaseGivesTheTokenBack(t *testing.T) {
	k := issuer(t)
	tok, _, _ := buy(t, k)
	set := NewSpentSet()
	if err := set.Reserve(tok); err != nil {
		t.Fatal(err)
	}
	set.Release(tok)
	if err := set.Reserve(tok); err != nil {
		t.Fatalf("after a release: %v", err)
	}
	if set.Len() != 0 {
		t.Fatal("a released token was counted spent")
	}
}

// Two requests with one token at once: one wins.
func TestSpentSetDoubleSpendRace(t *testing.T) {
	k := issuer(t)
	tok, _, _ := buy(t, k)
	set := NewSpentSet()
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if set.Reserve(tok) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d of 64 concurrent spends of one token won", wins)
	}
}

// A serial reused across two keys is two tokens: the set keys on the key too.
func TestSpentSetKeysOnTheKeyAndTheSerial(t *testing.T) {
	issuer(t)
	a := &Token{KeyID: "k1", Serial: bytes.Repeat([]byte{1}, serialLen)}
	b := &Token{KeyID: "k2", Serial: bytes.Repeat([]byte{1}, serialLen)}
	set := NewSpentSet()
	if set.Reserve(a) != nil || set.Reserve(b) != nil {
		t.Fatal("one serial under two keys counted as one")
	}
}

func TestNewIssuerKeyRefusesWeakOrWorthlessKeys(t *testing.T) {
	if _, err := NewIssuerKey(1024, 1, 1); err == nil {
		t.Error("a 1024-bit key")
	}
	if _, err := NewIssuerKey(2048, 1, 0); err == nil {
		t.Error("a token worth nothing")
	}
}

func TestTokenStringNamesNoSignature(t *testing.T) {
	k := issuer(t)
	tok, _, _ := buy(t, k)
	if s := tok.String(); bytes.Contains([]byte(s), tok.Sig[:8]) {
		t.Fatalf("%s", s)
	}
}

// sig+N satisfies the same equation; it is another byte string for the same token and must not
// verify. A token whose signature is small enough to be shifted by N and still fit is looked for.
func TestNonCanonicalSignatureIsRefused(t *testing.T) {
	k := issuer(t)
	pub := k.Public()
	limit := new(big.Int).Lsh(big.NewInt(1), uint(8*((pub.N.BitLen()+7)/8)))
	// Only a signature under limit-N has a second form of the same length. A modulus close to the limit leaves almost
	// none, so such a key is drawn again: at least one token in sixteen then has one.
	for enough := new(big.Int).Rsh(limit, 4); new(big.Int).Sub(limit, pub.N).Cmp(enough) < 0; pub = k.Public() {
		var err error
		if k, err = NewIssuerKey(DefaultKeyBits, 1, 1_000_000); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 600; i++ {
		tok, _, _ := buy(t, k)
		shifted := new(big.Int).Add(new(big.Int).SetBytes(tok.Sig), pub.N)
		if shifted.Cmp(limit) >= 0 {
			continue
		}
		alt := &Token{KeyID: tok.KeyID, Serial: tok.Serial, Sig: shifted.FillBytes(make([]byte, len(tok.Sig)))}
		if pub.Verify(alt) {
			t.Fatal("sig+N verifies as a second form of one token")
		}
		return
	}
	t.Fatal("no token small enough in 600 draws: the bench is blind")
}
