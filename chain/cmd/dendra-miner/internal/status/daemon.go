package status

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// The pieces of the daemon's heartbeat that are not a task's own state, ported from miner.py so that the
// daemon task (step 6 of G73) publishes them under the same names: the engine's version, the timing of an
// answer against the wait its client declared, and the bootstrap deposits retried.

// EngineVersion is miner.py::engine_version: {"engine": "ollama", "version": <as Ollama names it>} from
// GET <endpoint>/api/version, with version null and a why when it was not read; any other backend has no
// version. It never fails.
func EngineVersion(backend, endpoint string, timeout time.Duration) map[string]any {
	if backend != "ollama" {
		return map[string]any{"engine": backend, "version": nil, "why": "not an Ollama engine"}
	}
	ep := strings.TrimRight(endpoint, "/")
	if ep == "" {
		return map[string]any{"engine": "ollama", "version": nil, "why": "the engine's address is not known"}
	}
	unread := func(what string) map[string]any {
		return map[string]any{"engine": "ollama", "version": nil, "why": "not read (" + what + ")"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", ep+"/api/version", nil)
	if err != nil {
		return unread(fmt.Sprintf("%T", err))
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return unread(fmt.Sprintf("%T", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return unread("HTTPError")
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return unread(fmt.Sprintf("%T", err))
	}
	var d any
	if err := json.Unmarshal(b, &d); err != nil {
		return unread("JSONDecodeError")
	}
	m, _ := d.(map[string]any)
	v, _ := m["version"].(string)
	if v = strings.TrimSpace(v); v == "" {
		return map[string]any{"engine": "ollama", "version": nil, "why": "the answer names no version"}
	}
	if r := []rune(v); len(r) > 64 {
		v = string(r[:64])
	}
	return map[string]any{"engine": "ollama", "version": v}
}

// DeclaredWait is miner.py::declared_wait_s: the wait, in seconds, a request declares (a positive finite
// number in `wait_s`), or false.
func DeclaredWait(req map[string]any) (float64, bool) {
	n, ok := req["wait_s"].(json.Number)
	if !ok {
		if f, isFloat := req["wait_s"].(float64); isFloat {
			return f, f > 0 && !math.IsInf(f, 0) && !math.IsNaN(f)
		}
		return 0, false
	}
	f, err := n.Float64()
	if err != nil || !(f > 0) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// AnswerTiming is miner.py::answer_timing: "late" when the generation alone took longer than the
// declared wait, "on_time" otherwise, "" without a declared wait.
func AnswerTiming(genS float64, waitS float64, declared bool) string {
	if !declared {
		return ""
	}
	if genS > waitS {
		return "late"
	}
	return "on_time"
}

// The bootstrap deposits (miner.py::BOOTSTRAP_KINDS, BOOTSTRAP_RETRY_S, BOOTSTRAP_RETRY_MAX_S,
// BOOTSTRAP_DONE): a new miner deposits its encryption key and its attestation once registered, and each kind
// is done only when the relay accepted it or already held it; a refusal is tried again after a delay that
// doubles from a minute to an hour.
var (
	BootstrapKinds = []string{"pub", "attest"}
	bootstrapDone  = map[string]bool{"ok": true, "exists": true, "skipped": true, "unavailable": true}
)

const (
	attestationRenewal = 10 * time.Minute
	BootstrapRetry     = 60 * time.Second
	BootstrapRetryMax  = 3600 * time.Second
)

// BootstrapDeposits is miner.py::BootstrapDeposits.
type BootstrapDeposits struct {
	Retry, RetryMax time.Duration
	outcome         map[string]string
	delay           time.Duration
	nextAt          time.Time
	renewAt         time.Time
	rounds          int
}

// NewBootstrapDeposits starts with every kind untried.
func NewBootstrapDeposits() *BootstrapDeposits {
	return &BootstrapDeposits{Retry: BootstrapRetry, RetryMax: BootstrapRetryMax, outcome: map[string]string{}}
}

// Pending are the kinds still to deposit: never tried, or refused at the last round.
func (b *BootstrapDeposits) Pending() []string {
	var out []string
	for _, k := range BootstrapKinds {
		if !bootstrapDone[b.outcome[k]] {
			out = append(out, k)
		}
	}
	return out
}

// Complete says whether nothing is left to deposit.
func (b *BootstrapDeposits) Complete() bool { return len(b.Pending()) == 0 }

// Due reopens the attestation at renewal time and reports whether a round is owed.
func (b *BootstrapDeposits) Due(now time.Time) bool {
	if !b.renewAt.IsZero() && !now.Before(b.renewAt) {
		delete(b.outcome, "attest")
		b.renewAt = time.Time{}
		b.nextAt = now
		b.delay = 0
	}
	return !b.Complete() && !now.Before(b.nextAt)
}

// Record keeps what one deposit came to; a kind that is not a bootstrap deposit is refused.
func (b *BootstrapDeposits) Record(kind, outcome string) error {
	for _, k := range BootstrapKinds {
		if k == kind {
			b.outcome[kind] = outcome
			return nil
		}
	}
	return fmt.Errorf("not a bootstrap deposit: %q", kind)
}

// CloseRound ends a round: nothing more to do, or the next attempt is due after a delay that doubles.
func (b *BootstrapDeposits) CloseRound(now time.Time) {
	b.rounds++
	if b.outcome["attest"] == "ok" && b.renewAt.IsZero() {
		b.renewAt = now.Add(attestationRenewal)
	}
	if b.Complete() {
		b.nextAt = time.Time{}
		return
	}
	if b.delay <= 0 {
		b.delay = b.Retry
	} else {
		b.delay = min(b.delay*2, b.RetryMax)
	}
	b.nextAt = now.Add(b.delay)
}

// Status is the heartbeat's bootstrap_deposits (miner.py::BootstrapDeposits.to_status).
func (b *BootstrapDeposits) Status() map[string]any {
	out := map[string]any{"complete": b.Complete(), "rounds": b.rounds, "next_at": nil}
	for _, k := range BootstrapKinds {
		if v, ok := b.outcome[k]; ok {
			out[k] = v
		} else {
			out[k] = nil
		}
	}
	if !b.Complete() && b.rounds > 0 {
		out["next_at"] = b.nextAt.Unix()
	}
	return out
}
