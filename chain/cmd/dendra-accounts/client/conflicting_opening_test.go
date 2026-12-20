package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

// The gateway refused hash C, but opening A for the same job funded escrow.
func TestIndexedOpeningAfterRefusal(t *testing.T) {
	for _, outcome := range []string{"settled", "refunded"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			reply := fmt.Sprintf(`{"error":{"code":"opening_refused"},"workload":{"opening_refused":true,"chain_code":5,"debit_hashes":[%q],"open_until_height":42,"debit_until_height":50}}`, strings.Repeat("C", 64))
			w, _, dir := stepSetup(t, "10000", reply, 409)
			w.cfg.gas, w.cfg.jobMax = 7, 128
			if _, err := w.step(ctx); err != nil {
				t.Fatal(err)
			}
			s, err := loadState(filepath.Join(dir, "state.json"))
			if err != nil || s.Pending == "" {
				t.Fatal("missing initial reservation", err)
			}
			j := s.Active
			w.http.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				out.WriteHeader(http.StatusNotFound)
				return out.Result(), nil
			})
			included := func(hash, height, message string, debit int) receipt {
				t.Helper()
				raw := fmt.Sprintf(`{"txhash":%q,"height":%q,"code":0,"timestamp":"2026-12-01T11:00:00Z",
					"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"%dudndr"}]}],
					"tx":{"body":{"messages":[{"@type":%q,"creator":%q,"job_id":%q,"fee":"100"}]}}}`,
					hash, height, testAddress, debit, message, testAddress, j.JobID)
				var r receipt
				if err := json.Unmarshal([]byte(raw), &r); err != nil {
					t.Fatal(err)
				}
				return r
			}
			open := included(strings.Repeat("A", 64), "42", "/dendra.jobs.v1.MsgOpenJob", 107)
			h := history{head: 50, cost: 107, receipts: []receipt{open}}
			wantCost := int64(7)
			if outcome == "settled" {
				settle := included(strings.Repeat("D", 64), "50", "/dendra.jobs.v1.MsgSettleSemantic", 7)
				h.receipts = append(h.receipts, settle)
				h.settled, h.cost = true, 114
				wantCost = 114
			} else {
				h.indexed.Openings = map[string]workloadbudget.Opening{j.JobID: {Hash: open.Hash, Height: 42, Fee: 100}}
				s.Refunds = workloadbudget.Refunds{open.Hash: 50}
			}
			reserved := s.Reservation
			if err := w.reconcile(ctx, &s, h); err != nil {
				t.Fatal(err)
			}
			if s.Pending != j.JobID || s.Reservation != reserved || j.Cost != nil {
				t.Fatalf("released while the reported hash could still debit at head %d", h.head)
			}
			if j.OpeningRefused == nil || !*j.OpeningRefused {
				t.Fatal("indexed escrow cleared the conflicting refusal before the debit window closed")
			}
			h.head++
			if err := w.reconcile(ctx, &s, h); err != nil {
				t.Fatal(err)
			}
			if s.Pending != "" || s.Reservation != 0 {
				t.Fatalf("%s job with a conflicting refusal still holds its worker: reservation=%d", outcome, s.Reservation)
			}
			if j.OpeningRefused == nil || *j.OpeningRefused || j.Cost == nil || *j.Cost != wantCost ||
				s.Questions != 1 || s.Use[j.Model] != (usage{Turns: 1, Reserved: wantCost}) {
				t.Fatalf("incorrect accounting after %s opening: cost=%v questions=%d usage=%+v", outcome, j.Cost, s.Questions, s.Use[j.Model])
			}
		})
	}
}
