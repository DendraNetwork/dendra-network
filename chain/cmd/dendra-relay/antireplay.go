package main

// Replay protection for a signed write, and freshness, which is a different property.
//
// The guard keeps, per writing key, the highest accepted height and the exact digest of recent
// messages. A replay carries a height at or below the high-water and an already-seen digest: it is
// refused without querying any chain.
//
//   NOMINAL  = high-water + digest + |height - head| <= window
//   DEGRADED = high-water + digest             (only the window drops out)
//
// A halted chain must not destroy audit evidence, so an unknown head degrades the guard instead of
// refusing. Acceptance at >= (several messages at the same height are legitimate, several reveals
// in one block); the digest discriminates at equal height.
//
// Provenance of the height is a type, not a convention: only sealHeight produces a SealedHeight,
// and it reads the value back from the signed bytes. A height from anywhere else cannot reach the
// high-water without a visible conversion at the call site.

import (
	"fmt"
	"sync"
	"time"
)

const (
	regimeNominal  = "NOMINAL"
	regimeDegraded = "DEGRADED"
)

// Refusal reasons of the guard. The value travels in the 401 body and the /stats refusal table, so
// the words are fixed.
const (
	reasonReplay           = "REPLAY"
	reasonHeightRegression = "HEIGHT_REGRESSION"
	reasonTooOld           = "TOO_OLD"
	reasonTooFarAhead      = "TOO_FAR_AHEAD"
	reasonMalformedReplay  = "MALFORMED"
	reasonUnsealedHeight   = "UNSEALED_HEIGHT"
)

// SealedHeight is a height whose provenance is named: it was read back from the signed bytes. The
// distinct type is what keeps an account sequence, an argument the writer controls, from entering
// the high-water by resemblance.
type SealedHeight uint64

// replayGuard is the question the verdict asks at its last stage. A name of its own, so the
// benches can count the calls with a spy while the live relay passes its concrete guard, and a
// signed request passes the guard that reads its price first.
type replayGuard interface {
	verify(writingKey []byte, height SealedHeight, digest []byte, head *uint64) replayVerdict
}

// sealHeight reads the height back from a signed message and marks it as such. Call it only after
// signature verification: a height read from bytes nobody authenticated is no better than one
// supplied by a caller.
func sealHeight(message []byte) (SealedHeight, error) {
	h, err := messageHeight(message)
	if err != nil {
		return 0, err
	}
	return SealedHeight(h), nil
}

// replayVerdict is the answer of the guard: the decision, the regime it was taken in, and the
// reason on a refusal.
type replayVerdict struct {
	accepted bool
	regime   string
	reason   string
	detail   string
}

// digestedEntry is one accepted digest with its acceptance time, kept in insertion order so the
// purge stops at the first still-young entry.
type digestedEntry struct {
	digest string
	at     float64
}

// Antireplay holds the seen digests and the per-key high-water. The clock is injected, so the
// guard is exercised without waiting for time to pass. The retention must equal the store's own:
// a digest forgotten before its entry is evicted reopens the very window this guard closes.
//
// Every request calls the guard from its own goroutine, so mu covers every field below it. It is a
// leaf: nothing under it takes another lock, reads the disk or the network.
type Antireplay struct {
	clock            func() float64
	retention        float64
	window           uint64
	mu               sync.Mutex
	high             map[string]uint64
	seen             map[string]float64
	order            []digestedEntry
	acceptedNominal  int
	acceptedDegraded int
	refusals         map[string]int64
}

// newAntireplay builds the guard. A zero or negative retention, or a zero window, is a broken
// construction and is refused rather than guessed around.
func newAntireplay(clock func() float64, retention float64, window int) (*Antireplay, error) {
	if clock == nil {
		return nil, fmt.Errorf("clock must be a function")
	}
	if retention <= 0 {
		return nil, fmt.Errorf("retention must be > 0 (got %v)", retention)
	}
	if window <= 0 {
		return nil, fmt.Errorf("window must be an integer > 0 (got %v)", window)
	}
	return &Antireplay{
		clock:     clock,
		retention: retention,
		window:    uint64(window),
		high:      map[string]uint64{},
		seen:      map[string]float64{},
		refusals:  map[string]int64{},
	}, nil
}

// purge forgets digests older than the retention. The high-water is never forgotten: it costs one
// integer per key, and forgetting it would authorise going backwards. The scan stops at the first
// still-young entry, so the cost follows what expires, never the occupancy. The caller holds mu.
func (a *Antireplay) purge() {
	cutoff := a.clock() - a.retention
	dropped := 0
	for _, e := range a.order {
		if e.at >= cutoff {
			break
		}
		delete(a.seen, e.digest)
		dropped++
	}
	if dropped > 0 {
		a.order = a.order[dropped:]
	}
}

// refuse counts the refusal under its reason and returns the verdict. The caller holds mu.
func (a *Antireplay) refuse(regime, reason, detail string) replayVerdict {
	a.refusals[reason]++
	return replayVerdict{false, regime, reason, detail}
}

// verify is the verdict on one signed write, already attributed. The write is recorded only when
// accepted: a refusal must not consume the high-water, or one out-of-window message would block
// every message after it.
func (a *Antireplay) verify(writingKey []byte, height SealedHeight, digest []byte, head *uint64) replayVerdict {
	a.mu.Lock()
	defer a.mu.Unlock()
	regime := regimeDegraded
	if head != nil {
		regime = regimeNominal
	}
	if len(writingKey) == 0 {
		return a.refuse(regime, reasonMalformedReplay, "writing key empty or not bytes")
	}
	if len(digest) != 32 {
		return a.refuse(regime, reasonMalformedReplay, fmt.Sprintf("digest of %d bytes, 32 expected", len(digest)))
	}
	a.purge()
	key := string(writingKey)
	dig := string(digest)

	if _, ok := a.seen[dig]; ok {
		return a.refuse(regime, reasonReplay, "digest already accepted")
	}
	h, has := a.high[key]
	if has && uint64(height) < h {
		return a.refuse(regime, reasonHeightRegression, fmt.Sprintf("height SealedHeight(%d) < high-water %d", uint64(height), h))
	}
	if head != nil {
		// The window sits on the past side only while the head is tall enough for it: a young
		// head subtracts to nothing rather than wrapping around.
		if *head > a.window && uint64(height) < *head-a.window {
			return a.refuse(regimeNominal, reasonTooOld, fmt.Sprintf("height %d < head %d - %d", uint64(height), *head, a.window))
		}
		if uint64(height) > *head+a.window {
			return a.refuse(regimeNominal, reasonTooFarAhead, fmt.Sprintf("height %d > head %d + %d", uint64(height), *head, a.window))
		}
	}
	a.seen[dig] = a.clock()
	a.order = append(a.order, digestedEntry{dig, a.seen[dig]})
	if !has || uint64(height) > h {
		a.high[key] = uint64(height)
	}
	if regime == regimeNominal {
		a.acceptedNominal++
	} else {
		a.acceptedDegraded++
	}
	return replayVerdict{accepted: true, regime: regime}
}

// forget drops the digest of a write this guard accepted and the store could not take, so the same
// message can be sent again. Only the request that recorded the digest may call it. The high-water
// stays. The entry leaves the order too: kept there, it would age out a later acceptance early.
func (a *Antireplay) forget(digest []byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	dig := string(digest)
	delete(a.seen, dig)
	for i := len(a.order) - 1; i >= 0; i-- {
		if a.order[i].digest == dig {
			a.order = append(a.order[:i], a.order[i+1:]...)
			return
		}
	}
}

// summary is one line a post-mortem can read back: the counts per regime and per reason.
func (a *Antireplay) summary() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := ""
	for _, k := range sortedKeys(a.refusals) {
		if r != "" {
			r += " "
		}
		r += fmt.Sprintf("%s=%d", k, a.refusals[k])
	}
	if r == "" {
		r = "none"
	}
	return fmt.Sprintf("ANTIREPLAY nominal=%d degraded=%d writers=%d digests=%d refusals[%s]",
		a.acceptedNominal, a.acceptedDegraded, len(a.high), len(a.seen), r)
}

// timeNowSeconds is the clock the live relay injects.
func timeNowSeconds() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}
