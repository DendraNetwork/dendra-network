package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"math/bits"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The trial token of the free tier, without any identity. The page asks for a challenge, finds a
// nonce whose hash with it starts with `bits` zero bits (a proof of work, done in the browser),
// and trades the pair for a token that every free question carries. The challenge and the token
// are sealed with an HMAC-SHA256 whose key is drawn at start and never written: a restart voids
// every challenge and every token, while the counters of the buckets survive in the quota file.
// A challenge lives challengeTTL and serves once; the spent ones are held in memory, at most
// maxSpentChallenges (full is a 503, never an unchecked pass).

const (
	challengeTTL       = 300 * time.Second
	trialTokenTTL      = 24 * time.Hour
	maxSpentChallenges = 200_000
	maxNonceLen        = 64
	trialTokenPrefix   = "dft1."
)

var reNonce = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
var reHex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

type trialIssuer struct {
	key  []byte
	bits int
	now  func() time.Time

	mu    sync.Mutex
	spent map[string]time.Time // challenge nonce part -> its expiry
}

func newTrialIssuer(bits int) (*trialIssuer, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return &trialIssuer{key: key, bits: bits, now: time.Now, spent: map[string]time.Time{}}, nil
}

func (t *trialIssuer) mac(parts ...string) string {
	h := hmac.New(sha256.New, t.key)
	h.Write([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// challenge is "c1.<issued unix>.<16 random bytes hex>.<bits>.<mac>".
func (t *trialIssuer) challenge() (string, error) {
	r := make([]byte, 16)
	if _, err := rand.Read(r); err != nil {
		return "", err
	}
	issued := strconv.FormatInt(t.now().Unix(), 10)
	rnd := hex.EncodeToString(r)
	b := strconv.Itoa(t.bits)
	return strings.Join([]string{"c1", issued, rnd, b, t.mac("chal", "c1", issued, rnd, b)}, "."), nil
}

// leadingZeroBits counts the leading zero bits of a hash.
func leadingZeroBits(sum []byte) int {
	n := 0
	for _, by := range sum {
		if by == 0 {
			n += 8
			continue
		}
		return n + bits.LeadingZeros8(by)
	}
	return n
}

// proofError is a refused proof, with the code the page reads.
type proofError struct{ code, msg string }

func (e *proofError) Error() string { return e.msg }

// redeem checks a solved challenge and spends it. The checks: the shape, the seal, the age (not
// expired, not from the future), the difficulty in force, the work itself, and that the
// challenge was never redeemed before.
func (t *trialIssuer) redeem(challenge, nonce string) error {
	parts := strings.Split(challenge, ".")
	if len(parts) != 5 || parts[0] != "c1" || !reNonce.MatchString(nonce) || len(nonce) > maxNonceLen {
		return &proofError{"invalid_proof", "the proof is not well formed"}
	}
	issuedS, rnd, bitsS, mac := parts[1], parts[2], parts[3], parts[4]
	if !reHex32.MatchString(rnd) || !reHex32.MatchString(mac) || !reDigits.MatchString(issuedS) || !reDigits.MatchString(bitsS) {
		return &proofError{"invalid_proof", "the proof is not well formed"}
	}
	if !hmac.Equal([]byte(mac), []byte(t.mac("chal", "c1", issuedS, rnd, bitsS))) {
		return &proofError{"invalid_proof", "the challenge was not issued by this gateway (or it restarted)"}
	}
	issued, err := strconv.ParseInt(issuedS, 10, 64)
	if err != nil {
		return &proofError{"invalid_proof", "the proof is not well formed"}
	}
	now := t.now()
	age := now.Sub(time.Unix(issued, 0))
	if age > challengeTTL || age < -5*time.Second {
		return &proofError{"challenge_expired", "the challenge has expired: ask for a new one"}
	}
	if b, err := strconv.Atoi(bitsS); err != nil || b != t.bits {
		return &proofError{"challenge_expired", "the difficulty changed: ask for a new challenge"}
	}
	sum := sha256.Sum256([]byte(challenge + ":" + nonce))
	if leadingZeroBits(sum[:]) < t.bits {
		return &proofError{"invalid_proof", "the proof of work does not meet the difficulty"}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, used := t.spent[rnd]; used {
		return &proofError{"invalid_proof", "this challenge was already used"}
	}
	if len(t.spent) >= maxSpentChallenges {
		// Pruned only when full: a sweep on every proof would make each one cost the whole set.
		for k, exp := range t.spent {
			if now.After(exp) {
				delete(t.spent, k)
			}
		}
	}
	if len(t.spent) >= maxSpentChallenges {
		return &proofError{"free_busy", "too many proofs are being checked now (please retry in a moment)"}
	}
	t.spent[rnd] = time.Unix(issued, 0).Add(challengeTTL + 5*time.Second)
	return nil
}

// spentFull says whether the set of spent challenges is full of challenges not yet expired: no
// proof is redeemed until some expire, and /v1/free/status says so.
func (t *trialIssuer) spentFull() bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.spent) < maxSpentChallenges {
		return false
	}
	now := t.now()
	for k, exp := range t.spent {
		if now.After(exp) {
			delete(t.spent, k)
		}
	}
	return len(t.spent) >= maxSpentChallenges
}

// token is "dft1.<id>.<expiry unix>.<mac>", valid trialTokenTTL.
func (t *trialIssuer) token() (string, time.Time, error) {
	r := make([]byte, 16)
	if _, err := rand.Read(r); err != nil {
		return "", time.Time{}, err
	}
	id := hex.EncodeToString(r)
	exp := t.now().Add(trialTokenTTL).Unix()
	expS := strconv.FormatInt(exp, 10)
	return trialTokenPrefix + id + "." + expS + "." + t.mac("tok", id, expS), time.Unix(exp, 0).UTC(), nil
}

// check reads a trial token: its id when the seal holds and it has not expired.
func (t *trialIssuer) check(tok string) (string, bool) {
	if t == nil || !strings.HasPrefix(tok, trialTokenPrefix) || len(tok) > 128 {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(tok, trialTokenPrefix), ".")
	if len(parts) != 3 || !reHex32.MatchString(parts[0]) || !reDigits.MatchString(parts[1]) || !reHex32.MatchString(parts[2]) {
		return "", false
	}
	if !hmac.Equal([]byte(parts[2]), []byte(t.mac("tok", parts[0], parts[1]))) {
		return "", false
	}
	exp, err := strconv.ParseInt(parts[1], 10, 64)
	now := t.now()
	if err != nil || !now.Before(time.Unix(exp, 0)) || time.Unix(exp, 0).After(now.Add(trialTokenTTL+time.Minute)) {
		return "", false
	}
	return parts[0], true
}

// addressBucket is the quota bucket of a client address: the whole IPv4 address, the /64 of an
// IPv6 one; net48 is the /48 of an IPv6 address ("" for IPv4), where token issuance is also
// capped. "ip:port" and "[ipv6]:port" are read as their address (a front may write the port). An
// address that still does not parse falls in one bucket shared by all such addresses: a value
// that cannot be read never opens a fresh quota (security review S2b).
func addressBucket(addr string) (bucket, net48 string) {
	addr = strings.TrimSpace(addr)
	ip := net.ParseIP(addr)
	if ip == nil {
		if host, _, err := net.SplitHostPort(addr); err == nil {
			ip = net.ParseIP(host)
		}
	}
	if ip == nil {
		return "raw:unreadable", ""
	}
	if v4 := ip.To4(); v4 != nil {
		return "v4:" + v4.String(), ""
	}
	ip16 := ip.To16()
	b64 := net.IP(append(append([]byte{}, ip16[:8]...), make([]byte, 8)...))
	n48 := net.IP(append(append([]byte{}, ip16[:6]...), make([]byte, 10)...))
	return "v6:" + b64.String() + "/64", "v6:" + n48.String() + "/48"
}

// nextUTCMidnight is when the day's counters reset.
func nextUTCMidnight(now time.Time) time.Time {
	y, m, d := now.UTC().Date()
	return time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC)
}
