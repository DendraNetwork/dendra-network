package engine

import (
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
)

// How fast the engine reads a prompt, which a search needs to know before it adds pages to one. The slowest of the last
// measures counts: an engine that still holds the start of a prompt reads it again in no time.
const (
	readingLeast = 64 // tokens; fewer measure nothing
	readingKept  = 8
	readingHold  = 3 * time.Hour
)

type reading struct {
	at   time.Time
	rate float64 // tokens a second
}

var (
	readingsMu sync.Mutex
	readings   = map[[2]string][]reading{} // of an engine's endpoint and model
	started    = map[[2]string]bool{}      // engines that loaded the model and have read nothing since
)

// justLoaded leaves the next reading out. The first prompt after a load can pay for the start of the engine, as much as 80 s,
// and as the slowest reading it would count for hours.
func (e *Engine) justLoaded() {
	readingsMu.Lock()
	defer readingsMu.Unlock()
	started[e.restKey()] = true
}

func (e *Engine) noteReading(tokens uint64, spent time.Duration, now time.Time) {
	readingsMu.Lock()
	defer readingsMu.Unlock()
	if started[e.restKey()] { // a prompt too short to be a measure has paid as well
		delete(started, e.restKey())
		return
	}
	if tokens < readingLeast || tokens > 1<<31 || spent <= 0 || spent > 24*time.Hour {
		return
	}
	last := append(readings[e.restKey()], reading{now, float64(tokens) / spent.Seconds()})
	readings[e.restKey()] = last[max(0, len(last)-readingKept):]
}

// ReadingSpeed is how many tokens a second the model reads on this machine, 0 when that was not measured in the last hours.
func (e *Engine) ReadingSpeed(now time.Time) float64 {
	readingsMu.Lock()
	defer readingsMu.Unlock()
	slowest := 0.0
	for _, r := range readings[e.restKey()] {
		if since := now.Sub(r.at); since >= 0 && since < readingHold && (slowest == 0 || r.rate < slowest) {
			slowest = r.rate
		}
	}
	return slowest
}

// OutputLimit is the number of tokens an answer may take, from the limit of its request; 0 is the default.
func OutputLimit(limit int) int {
	if limit == 0 {
		limit = config.IntEnv("OLLAMA_NUM_PREDICT", 2048)
	}
	return min(max(64, limit), OutputLimitMax())
}

// OutputLimitMax is the most that any answer may take.
func OutputLimitMax() int { return config.IntEnv("OLLAMA_NUM_PREDICT_MAX", 8192) }

// AnswerPlain is AnswerLive without the reasoning, for a question that has no time left for it.
func (e *Engine) AnswerPlain(prompt string, limit int, tell Tell) (string, int, int, error) {
	return e.direct(prompt, limit, 0, tell)
}
