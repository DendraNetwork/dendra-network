package pseudonym

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"testing"
)

func seed() []byte {
	m := make([]byte, 32)
	for i := range m {
		m[i] = byte(i)
	}
	return m
}

// Known answers computed with an independent implementation (Python hmac and hashlib), so the
// derivation is pinned against a second reading of the same text.
func TestDeriveJobSecretKnownAnswers(t *testing.T) {
	for index, want := range map[uint64]string{
		0:       "205909fbe47c72250aa8c0534c9bd5a402a72d98a6542d451d53e0a8c0e9e02f",
		1:       "abf607ff88836491038ace0c700c08c259a7dafc82467c2cf62fe903c9c34f7b",
		1 << 40: "864fe2ff337e33eefbc840251d875c8c53b6a3325df9f02bd7a53b9f8a66a949",
	} {
		got, err := DeriveJobSecret(seed(), index)
		if err != nil || hex.EncodeToString(got) != want {
			t.Errorf("index %d: %x %v, want %s", index, got, err, want)
		}
	}
}

// One key per job: distinct per index, distinct per seed, and stable (a device that lost its state
// finds its keys again by walking the indexes).
func TestDeriveJobSecretIsOnePerJob(t *testing.T) {
	seen := map[string]uint64{}
	for i := uint64(0); i < 2000; i++ {
		k, err := DeriveJobSecret(seed(), i)
		if err != nil {
			t.Fatal(err)
		}
		if j, dup := seen[string(k)]; dup {
			t.Fatalf("jobs %d and %d share a key", j, i)
		}
		seen[string(k)] = i
		again, _ := DeriveJobSecret(seed(), i)
		if !bytes.Equal(k, again) {
			t.Fatalf("index %d is not stable", i)
		}
	}
	other := append(seed(), 1)
	a, _ := DeriveJobSecret(seed(), 0)
	b, _ := DeriveJobSecret(other, 0)
	if bytes.Equal(a, b) {
		t.Error("two seeds give one key")
	}
}

func TestDeriveJobSecretIsAValidScalar(t *testing.T) {
	for i := uint64(0); i < 500; i++ {
		k, _ := DeriveJobSecret(seed(), i)
		n := new(big.Int).SetBytes(k)
		if len(k) != 32 || n.Sign() <= 0 || n.Cmp(secp256k1N) >= 0 {
			t.Fatalf("index %d: %x is not in [1, n-1]", i, k)
		}
	}
}

func TestDeriveJobSecretRefusesAShortSeed(t *testing.T) {
	if _, err := DeriveJobSecret(make([]byte, 31), 0); err != ErrShortMaster {
		t.Fatalf("a 31-byte seed: %v", err)
	}
}

// The secp256k1 order: a wrong constant would let an invalid scalar through, or reject a valid one.
func TestSecp256k1OrderConstant(t *testing.T) {
	if got := secp256k1N.Text(16); got != "fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141" {
		t.Fatalf("order = %s", got)
	}
}

func TestValidScalarBounds(t *testing.T) {
	be := func(n *big.Int) []byte { return n.FillBytes(make([]byte, 32)) }
	one := big.NewInt(1)
	for name, c := range map[string]struct {
		v    []byte
		want bool
	}{
		"zero":  {be(big.NewInt(0)), false},
		"one":   {be(one), true},
		"n-1":   {be(new(big.Int).Sub(secp256k1N, one)), true},
		"n":     {be(secp256k1N), false},
		"n+1":   {be(new(big.Int).Add(secp256k1N, one)), false},
		"2^256": {bytes.Repeat([]byte{0xff}, 32), false},
	} {
		if got := validScalar(c.v); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// A rejected block moves to the next counter, and the result is still a function of seed and index.
func TestDeriveRetriesOnARejectedBlock(t *testing.T) {
	prk := bytes.Repeat([]byte{7}, 32)
	first, _ := deriveWith(prk, 5, func([]byte) bool { return true })
	calls := 0
	second, err := deriveWith(prk, 5, func([]byte) bool { calls++; return calls > 1 })
	if err != nil || calls != 2 || bytes.Equal(first, second) {
		t.Fatalf("calls=%d err=%v equal=%v", calls, err, bytes.Equal(first, second))
	}
	if _, err := deriveWith(prk, 5, func([]byte) bool { return false }); err == nil {
		t.Fatal("an always-rejected derivation returned a key")
	}
}
