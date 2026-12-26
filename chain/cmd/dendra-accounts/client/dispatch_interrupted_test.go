package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func TestInterruptedDispatchRecordsIndexedOpening(t *testing.T) {
	w, _, dir := stepSetup(t, "10000", `{"status":"waiting for primary answer"}`, http.StatusAccepted)
	ctx := t.Context()
	path := filepath.Join(dir, "state.json")
	if sent, err := w.step(ctx); !sent || err != nil {
		t.Fatalf("initial dispatch did not leave a reservation: sent=%v, error=%v", sent, err)
	}
	s, err := loadState(path)
	if err != nil || s.Pending == "" {
		t.Fatalf("cannot read the reserved job: %q, %v", s.Pending, err)
	}
	id := s.Pending
	key, err := json.Marshal(fixtureKey)
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	w.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	opened := false
	base := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/reconcile"):
			out.WriteHeader(http.StatusGone)
			fmt.Fprintf(out, `{"error":{"code":"dispatch_interrupted"},"workload":{"job_id":%q,"interrupted":true,"open_until_height":42,"debit_until_height":42,"message":"private gateway interrupted during dispatch"}}`, id)
		case opened && strings.Contains(r.URL.Path, "/account_info/"):
			fmt.Fprintf(out, `{"info":{"address":%q,"sequence":"1","pub_key":%s}}`, testAddress, key)
		case opened && strings.HasSuffix(r.URL.Path, "/txs") && strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent"):
			fmt.Fprint(out, searched(t, r, fmt.Sprintf(`{"total":"1","tx_responses":[{"txhash":"%064X","height":"40","timestamp":"2026-12-01T11:00:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"101udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"0"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":%q,"job_id":%q,"fee":"100"}]}}}]}`, 1, testAddress, key, testAddress, id)))
		case opened && strings.HasSuffix(r.URL.Path, "/job/"+id):
			fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"state":"open","fee":"100"}}`, id, testAddress)
		case opened && strings.HasSuffix(r.URL.Path, "/beacon/"+id):
			fmt.Fprintf(out, `{"beacon":{"job_id":%q}}`, id)
		default:
			return base.RoundTrip(r)
		}
		return out.Result(), nil
	})

	if sent, err := w.step(ctx); sent || err != nil {
		t.Fatalf("interrupted dispatch did not preserve the reservation: sent=%v, error=%v", sent, err)
	}
	s, err = loadState(path)
	if err != nil || s.Active == nil || s.Active.JobID != id || s.Active.ErrorCode != "dispatch_interrupted" {
		t.Fatalf("the 410 must remain an interruption until an opening is indexed: %+v, %v", s.Active, err)
	}

	opened = true
	if sent, err := w.step(ctx); sent || err != nil {
		t.Fatalf("indexed opening did not preserve the pending job: sent=%v, error=%v", sent, err)
	}
	s, err = loadState(path)
	if err != nil || s.Active == nil || s.Active.JobID != id || s.Active.ErrorCode != "opened_delivery_unknown" {
		t.Fatalf("expected job %s to be checkpointed as opened_delivery_unknown: %+v, %v", id, s.Active, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "fixture-observation.json"))
	if err != nil {
		t.Fatal(err)
	}
	var j workloadobs.Job
	if err := json.Unmarshal(raw, &j); err != nil {
		t.Fatal(err)
	}
	if j.JobID != id || j.ErrorCode != "opened_delivery_unknown" || j.HTTPStatus != http.StatusGone ||
		j.Answer != nil || j.Match != nil || j.Stages["settle"].Height != 0 ||
		j.Stages["open"].Height != 40 || j.Escrow == nil || *j.Escrow != 100 || s.Spent != 101 {
		t.Fatalf("incorrect interrupted-job observation or accounting: %+v, spent %d", j, s.Spent)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "job "+id+" recorded as opened_delivery_unknown") {
		t.Fatalf("operator log does not identify interrupted job %s: %v", id, logs)
	}
}

func TestInterruptedDispatchKeepsClassificationAfterPayment(t *testing.T) {
	for _, proof := range []struct {
		name         string
		settled      bool
		openingState string
	}{
		{name: "indexed_settlement", settled: true, openingState: "open"},
		{name: "external_payment", openingState: "open+paid"},
	} {
		t.Run(proof.name, func(t *testing.T) {
			now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			const id = "interrupted-job"
			j := &workloadobs.Job{
				JobID: id, Time: now, HTTPStatus: http.StatusGone, GatewayReceipt: true,
				Interrupted: true, ErrorCode: "dispatch_interrupted", OpenUntil: 42, DebitUntil: 42,
				Stages: map[string]workloadobs.Stage{},
			}
			s := state{jobSlot: jobSlot{Active: j, Pending: id}}
			h := history{
				head: 43, cost: 101, settled: proof.settled,
				indexed: workloadbudget.History{Openings: map[string]workloadbudget.Opening{
					id: {Hash: strings.Repeat("A", 64), Height: 40, Fee: 100, State: proof.openingState},
				}},
			}
			var recorded string
			w := workload{
				now:  func() time.Time { return now },
				logf: t.Logf,
				put: func(_ context.Context, job *workloadobs.Job) error {
					recorded = job.ErrorCode
					return nil
				},
			}
			if err := w.reconcile(t.Context(), &s, h); err != nil {
				t.Fatal(err)
			}
			if recorded != "dispatch_interrupted" || s.Pending != "" || j.Cost == nil || *j.Cost != h.cost {
				t.Fatalf("expected the original interruption code and a closed accounting slot, got code %q, pending %q, cost %v", recorded, s.Pending, j.Cost)
			}
		})
	}
}
