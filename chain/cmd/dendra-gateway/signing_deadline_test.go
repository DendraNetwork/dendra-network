package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// The quote came from block 41 (timeout 42). Block 42 commits before the
// signer's recheck. The earliest possible inclusion is then block 43 > 42.
func TestOpeningAtCommittedTimeout(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	idx := installSignerIndex(t, c)
	m := reserveFixture(t, c, deliveryID)
	idx.height = 42
	err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m)
	calls, _ := os.ReadFile(os.Getenv("GW_LOG"))
	signed := ""
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "tx jobs open-job") && !strings.Contains(line, "--dry-run") {
			signed = line
		}
	}
	t.Logf("head=%d openUntil=%d err=%v", idx.height, m.openUntil, err)
	if err == nil || !strings.Contains(err.Error(), "signing height") || signed != "" {
		t.Fatalf("signed an opening at committed head %d with --timeout-height 42: %s", idx.height, signed)
	}
}

type signerTransport func(*http.Request) (*http.Response, error)

func (f signerTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSettlementReadsHeightUnderSigningLock(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	idx := installSignerIndex(t, c)
	m := reserveFixture(t, c, deliveryID)
	if err := c.openJobMetered(deliveryID, 100, "payer", "bench-text", m); err != nil {
		t.Fatal(err)
	}
	m.delivery = &privateDelivery{Model: "bench-text", Answer: "42"}
	idx.height = 46
	c.cfg.chainRead = "rest"
	base := c.http.Transport
	lock := signLock("payer")
	c.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != modelsPath {
			return base.RoundTrip(r)
		}
		h := idx.height
		if lock.TryLock() {
			lock.Unlock()
			h = 41 // Height visible before the queued settlement owns the key.
		}
		rec := httptest.NewRecorder()
		fmt.Fprintf(rec, `{"height":"%d"}`, h)
		return rec.Result(), nil
	})
	result, err := c.settleMetered(deliveryID, 100, "payer", 8000, m)
	log, readErr := os.ReadFile(os.Getenv("GW_LOG"))
	if err != nil || readErr != nil || !result.Settled || m.debitUntil != 48 || strings.Count(string(log), "--timeout-height 48") != 2 {
		t.Fatalf("settlement missed the locked height: result=%+v deadline=%d err=%v log=%s", result, m.debitUntil, err, log)
	}
}

func TestRefundPollingDeadline(t *testing.T) {
	c := privateOpeningFixture(t, "ok")
	if err := os.WriteFile(os.Getenv("GW_LOG"), []byte("tx jobs open-job\n"), 0600); err != nil {
		t.Fatal(err)
	}
	base := c.http.Transport
	polled := false
	c.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(r.URL.Path, "/dendra/jobs/v1/job/") {
			polled = true
			deadline, ok := r.Context().Deadline()
			if !ok || time.Until(deadline) >= time.Second {
				t.Errorf("refund poll can hold the budget lock for %v", time.Until(deadline))
			}
			return nil, fmt.Errorf("unavailable refund proof")
		}
		return base.RoundTrip(r)
	})
	reserveFixture(t, c, "w1123456789abcdef0123456789abcdef")
	if !polled {
		t.Fatal("missing refund poll")
	}
}
