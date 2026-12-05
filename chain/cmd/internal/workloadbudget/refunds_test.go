package workloadbudget

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"testing"
	"time"
)

// Refunds belong to the day of the opening. The opening's gas and unrelated debits stay charged.
func TestRefundProofAndReplay(t *testing.T) {
	day := "2026-12-02"
	at, _ := time.Parse(time.DateOnly, day)
	for _, tc := range []struct {
		name, opened, owner, fee, state string
		total, today                    int64
	}{
		{"same day", day, "owner", "100", "open+expired+refunded", 100, 100},
		{"previous day", "2026-12-01", "owner", "100", "open+expired+refunded", 100, 0},
		{"other account", day, "someone", "100", "open+expired+refunded", 0, 0},
		{"different escrow", day, "owner", "99", "open+expired+refunded", 0, 0},
		{"still open", day, "owner", "100", "open", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := History{Head: 160, Time: at, Openings: map[string]Opening{"job": {Hash: "opening", Day: tc.opened, Fee: 100, Debit: 101, Height: 40}}}
			known := Refunds{}
			get := func(_ context.Context, path string, height int64, out any) error {
				if path != "/dendra/jobs/v1/job/job" || height != 160 {
					t.Fatal("unbound proof", path, height)
				}
				raw, _ := json.Marshal(map[string]any{"job": map[string]string{"job_id": "job", "client": tc.owner, "fee": tc.fee, "state": tc.state}})
				return json.Unmarshal(raw, out)
			}
			for range 2 {
				if err := h.InspectOpenings(context.Background(), get, "owner", known, "", nil); err != nil || h.Refunded != tc.total || h.RefundedToday != tc.today {
					t.Fatal("incorrect refund", err, h)
				}
				get = nil // The signer replays durable proofs without another round trip before signing.
			}
			if tc.total > 0 {
				h.Head--
				if err := h.InspectOpenings(context.Background(), nil, "owner", known, "", nil); err == nil {
					t.Fatal("accepted a refund ahead of the snapshot")
				}
			}
		})
	}
}

func TestRefundPollingVisitsOutstandingJobs(t *testing.T) {
	h := History{Openings: map[string]Opening{}}
	for i := range 30 {
		id := strconv.Itoa(i)
		h.Openings[id] = Opening{Hash: id}
	}
	seen := map[string]bool{}
	cursor := ""
	for range 4 {
		ids := h.refundChecks(Refunds{}, "12", &cursor)
		if len(ids) > 9 || !slices.Contains(ids, "12") {
			t.Fatal("unbounded polling or missing selected worker", ids)
		}
		for _, id := range ids {
			seen[id] = true
		}
	}
	if len(seen) != len(h.Openings) {
		t.Fatal("missed outstanding jobs", seen)
	}
}
