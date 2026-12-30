package status

import (
	"fmt"
	"time"
)

// Retry unfinished deposits with a delay that doubles from one minute to one hour.
var (
	BootstrapKinds = []string{"pub", "attest"}
	bootstrapDone  = map[string]bool{"ok": true, "exists": true, "skipped": true, "unavailable": true}
)

const (
	attestationRenewal = 10 * time.Minute
	BootstrapRetry     = 60 * time.Second
	BootstrapRetryMax  = 3600 * time.Second
)

type BootstrapDeposits struct {
	Retry, RetryMax time.Duration
	outcome         map[string]string
	delay           time.Duration
	nextAt          time.Time
	renewAt         time.Time
	rounds          int
}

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
