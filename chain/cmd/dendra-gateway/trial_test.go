package main

import (
	"crypto/sha256"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Bench of the trial token (trial.go): a good proof, too few bits, an expired or future
// challenge, a replay, a forged seal, a restart, a full set of spent challenges; the token's own
// seal and expiry; the address buckets.

// solve finds a nonce for the challenge, as the page's worker does.
func solve(t *testing.T, challenge string, bits int) string {
	t.Helper()
	for i := 0; i < 1<<26; i++ {
		nonce := strconv.Itoa(i)
		sum := sha256.Sum256([]byte(challenge + ":" + nonce))
		if leadingZeroBits(sum[:]) >= bits {
			return nonce
		}
	}
	t.Fatal("no nonce found")
	return ""
}

// unsolve finds a nonce that does not meet the difficulty.
func unsolve(challenge string, bits int) string {
	for i := 0; ; i++ {
		nonce := strconv.Itoa(i)
		sum := sha256.Sum256([]byte(challenge + ":" + nonce))
		if leadingZeroBits(sum[:]) < bits {
			return nonce
		}
	}
}

// unsolveAbove finds a nonce with at least lo and fewer than hi leading zero bits.
func unsolveAbove(challenge string, lo, hi int) string {
	for i := 0; ; i++ {
		nonce := strconv.Itoa(i)
		sum := sha256.Sum256([]byte(challenge + ":" + nonce))
		if n := leadingZeroBits(sum[:]); n >= lo && n < hi {
			return nonce
		}
	}
}

func newBenchIssuer(t *testing.T, bits int, now *time.Time) *trialIssuer {
	t.Helper()
	ti, err := newTrialIssuer(bits)
	if err != nil {
		t.Fatal(err)
	}
	ti.now = func() time.Time { return *now }
	return ti
}

func proofCode(err error) string {
	if pe, ok := err.(*proofError); ok {
		return pe.code
	}
	if err == nil {
		return ""
	}
	return "?"
}

func TestLeadingZeroBits(t *testing.T) {
	for _, c := range []struct {
		in   []byte
		want int
	}{{[]byte{0x80}, 0}, {[]byte{0x01}, 7}, {[]byte{0, 0x40}, 9}, {[]byte{0, 0, 0}, 24}, {[]byte{0, 0xff}, 8}} {
		if got := leadingZeroBits(c.in); got != c.want {
			t.Errorf("leadingZeroBits(%x) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestTrialProofs(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	ti := newBenchIssuer(t, 12, &now)

	ch, _ := ti.challenge()
	nonce := solve(t, ch, 12)
	if err := ti.redeem(ch, nonce); err != nil {
		t.Fatalf("a good proof is refused: %v", err)
	}
	if code := proofCode(ti.redeem(ch, nonce)); code != "invalid_proof" {
		t.Errorf("a replay = %q, want invalid_proof", code)
	}
	ch2, _ := ti.challenge()
	if code := proofCode(ti.redeem(ch2, unsolve(ch2, 12))); code != "invalid_proof" {
		t.Errorf("too few bits = %q, want invalid_proof", code)
	}
	// A challenge whose bits were lowered by the client: the seal no longer holds.
	parts := strings.Split(ch2, ".")
	parts[3] = "1"
	forged := strings.Join(parts, ".")
	if code := proofCode(ti.redeem(forged, solve(t, forged, 1))); code != "invalid_proof" {
		t.Errorf("a forged difficulty = %q, want invalid_proof", code)
	}
	// A challenge drawn before the difficulty was raised is not redeemed under the new one: the
	// client is told to ask a new challenge, not that its work was wrong.
	low, _ := ti.challenge()
	lowNonce := unsolveAbove(low, 12, 16)
	ti.bits = 16
	if code := proofCode(ti.redeem(low, lowNonce)); code != "challenge_expired" {
		t.Errorf("a challenge of a lower difficulty = %q, want challenge_expired", code)
	}
	ti.bits = 12
	// Another gateway's challenge (or the same one after a restart): another key.
	other := newBenchIssuer(t, 12, &now)
	ch3, _ := other.challenge()
	if code := proofCode(ti.redeem(ch3, solve(t, ch3, 12))); code != "invalid_proof" {
		t.Errorf("a challenge of another key = %q, want invalid_proof", code)
	}
	// Expired, and from the future.
	ch4, _ := ti.challenge()
	n4 := solve(t, ch4, 12)
	now = now.Add(challengeTTL + time.Second)
	if code := proofCode(ti.redeem(ch4, n4)); code != "challenge_expired" {
		t.Errorf("an expired challenge = %q, want challenge_expired", code)
	}
	ch5, _ := ti.challenge()
	n5 := solve(t, ch5, 12)
	now = now.Add(-time.Minute)
	if code := proofCode(ti.redeem(ch5, n5)); code != "challenge_expired" {
		t.Errorf("a challenge from the future = %q, want challenge_expired", code)
	}
	now = now.Add(time.Minute)
	for _, bad := range [][2]string{{ch5, ""}, {ch5, strings.Repeat("1", 65)}, {ch5, "a b"}, {"c1.x", "1"}, {"", "1"}} {
		if code := proofCode(ti.redeem(bad[0], bad[1])); code != "invalid_proof" {
			t.Errorf("redeem(%q, %q) = %q, want invalid_proof", bad[0], bad[1], code)
		}
	}
}

func TestTrialSpentSetFull(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	ti := newBenchIssuer(t, 8, &now)
	for i := 0; i < maxSpentChallenges; i++ {
		ti.spent[strconv.Itoa(i)] = now.Add(time.Hour)
	}
	ch, _ := ti.challenge()
	n := solve(t, ch, 8)
	if code := proofCode(ti.redeem(ch, n)); code != "free_busy" {
		t.Errorf("a full set = %q, want free_busy", code)
	}
	// Once the spent challenges have expired, the set is swept and the proof passes.
	now = now.Add(2 * time.Hour)
	ch, _ = ti.challenge()
	if err := ti.redeem(ch, solve(t, ch, 8)); err != nil {
		t.Errorf("after the sweep: %v", err)
	}
}

func TestTrialTokens(t *testing.T) {
	now := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	ti := newBenchIssuer(t, 8, &now)
	tok, exp, err := ti.token()
	if err != nil || !exp.Equal(now.Add(trialTokenTTL)) {
		t.Fatalf("token: %v %v", exp, err)
	}
	id, ok := ti.check(tok)
	if !ok || len(id) != 32 {
		t.Fatalf("a fresh token is refused: %q %v", id, ok)
	}
	parts := strings.Split(strings.TrimPrefix(tok, trialTokenPrefix), ".")
	later := strconv.FormatInt(now.Add(48*time.Hour).Unix(), 10)
	for name, bad := range map[string]string{
		"another expiry under the same seal": trialTokenPrefix + parts[0] + "." + later + "." + parts[2],
		"another id under the same seal":     trialTokenPrefix + strings.Repeat("0", 32) + "." + parts[1] + "." + parts[2],
		"no prefix":                          strings.TrimPrefix(tok, trialTokenPrefix),
		"empty":                              "",
		"too long":                           tok + strings.Repeat("0", 200),
	} {
		if _, ok := ti.check(bad); ok {
			t.Errorf("%s: accepted", name)
		}
	}
	other := newBenchIssuer(t, 8, &now)
	if _, ok := other.check(tok); ok {
		t.Error("a token survives a restart (another key)")
	}
	now = now.Add(trialTokenTTL)
	if _, ok := ti.check(tok); ok {
		t.Error("an expired token is accepted")
	}
	var none *trialIssuer
	if _, ok := none.check(tok); ok {
		t.Error("no issuer accepts a token")
	}
}

func TestAddressBuckets(t *testing.T) {
	for _, c := range []struct{ addr, bucket, net48 string }{
		{"203.0.113.7", "v4:203.0.113.7", ""},
		{"::ffff:203.0.113.7", "v4:203.0.113.7", ""},
		{"2001:db8:1:2:3:4:5:6", "v6:2001:db8:1:2::/64", "v6:2001:db8:1::/48"},
		{"2001:db8:1:2:ffff::1", "v6:2001:db8:1:2::/64", "v6:2001:db8:1::/48"},
		{"2001:db8:1:3::1", "v6:2001:db8:1:3::/64", "v6:2001:db8:1::/48"},
		{"not-an-ip", "raw:unreadable", ""},
		{"another-one", "raw:unreadable", ""},
		{"203.0.113.7:51234", "v4:203.0.113.7", ""},
		{"[2001:db8:1:2::9]:443", "v6:2001:db8:1:2::/64", "v6:2001:db8:1::/48"},
	} {
		bucket, net48 := addressBucket(c.addr)
		if bucket != c.bucket || net48 != c.net48 {
			t.Errorf("addressBucket(%q) = %q %q, want %q %q", c.addr, bucket, net48, c.bucket, c.net48)
		}
	}
	if nextUTCMidnight(time.Date(2026, 11, 22, 23, 59, 0, 0, time.UTC)) != time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC) {
		t.Error("the next UTC midnight is wrong")
	}
}
