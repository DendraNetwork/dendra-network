package main

import (
	"math"
	"sync"
	"time"
)

// What the automatic choice of a model knows about speed: the seconds each model took to answer the
// free questions of this gateway. A model nobody asked lately is worth freeSpeedPrior, so a model
// known to be faster than that is kept, and one found slow is left for hours, then tried again.
const (
	freeSpeedPrior  = 60.0 // seconds
	freeSpeedMemory = 2 * time.Hour
	freeSpeedWeight = 0.5 // weight of the last answer against those before it

	// The automatic choice never pays this many times the fee of the cheapest model.
	freeAutoFeeRatio = 5
)

type freeSpeed struct {
	now  func() time.Time
	mu   sync.Mutex
	seen map[string]freeSpeedSeen
}

type freeSpeedSeen struct {
	seconds float64
	at      time.Time
}

func newFreeSpeed() *freeSpeed {
	return &freeSpeed{now: time.Now, seen: map[string]freeSpeedSeen{}}
}

func (s *freeSpeed) estimateLocked(model string, now time.Time) float64 {
	seen, ok := s.seen[model]
	if !ok {
		return freeSpeedPrior
	}
	age := max(now.Sub(seen.at), 0)
	return freeSpeedPrior + (seen.seconds-freeSpeedPrior)*math.Exp(-age.Seconds()/freeSpeedMemory.Seconds())
}

// estimate is the wait to expect from a model, in seconds.
func (s *freeSpeed) estimate(model string) float64 {
	if s == nil {
		return freeSpeedPrior
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.estimateLocked(model, s.now())
}

// observe records the wait of a question whose job was opened. The models come from the registry
// (freePrices), so the map stays as small as the registry.
func (s *freeSpeed) observe(model string, waited time.Duration) {
	if s == nil || waited < 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	seconds := waited.Seconds()
	if _, ok := s.seen[model]; ok {
		seconds = freeSpeedWeight*seconds + (1-freeSpeedWeight)*s.estimateLocked(model, now)
	}
	s.seen[model] = freeSpeedSeen{seconds, now}
}
