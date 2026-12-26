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

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

// A timeout checked before fee deduction leaves no entry in the spender index.
func TestIncludedTimeoutReleasesWorker(t *testing.T) {
	hash := strings.Repeat("B", 64)
	for _, tc := range []string{"confirmed", "previously counted", "debit", "at debit deadline", "wrong hash", "wrong job", "wrong payer", "success", "missing events", "future height", "wrong response height"} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			heads := []int64{100000, 200000, 300000}
			proofAt, includedAt, code := int64(300000), "43", 30
			if tc == "at debit deadline" {
				// Insufficient fee funds can fail ante at the signed timeout height.
				heads = []int64{42, 43}
				proofAt, includedAt, code = 42, "42", 5
			}
			reply := fmt.Sprintf(`{"error":{"code":"opening_refused"},"workload":{"opening_refused":true,"chain_code":%d,"debit_hashes":[%q],"open_until_height":42,"debit_until_height":42}}`, code, hash)
			w, _, dir := stepSetup(t, "10000", reply, 409)
			if _, err := w.step(ctx); err != nil {
				t.Fatal(err)
			}
			s, err := loadState(filepath.Join(dir, "state.json"))
			if err != nil || s.Pending == "" {
				t.Fatal("missing reservation", err)
			}
			j := s.Active
			counted := tc == "previously counted"
			if counted {
				// Earlier checkpoints could count dispatch before the refusal was reconciled.
				s.countQuestion()
			}
			msg := map[string]string{"@type": "/dendra.jobs.v1.MsgOpenJob", "creator": testAddress, "job_id": s.Pending}
			tx := map[string]any{"body": map[string]any{"messages": []any{msg}}}
			result := map[string]any{"txhash": hash, "height": includedAt, "code": code, "events": []any{}, "tx": tx}
			h := history{}
			switch tc {
			case "debit":
				result["events"] = []any{map[string]any{"type": "coin_spent", "attributes": []any{map[string]string{"key": "spender", "value": testAddress}, map[string]string{"key": "amount", "value": "100udndr"}}}}
			case "wrong hash":
				result["txhash"] = strings.Repeat("A", 64)
			case "wrong job":
				msg["job_id"] = "different"
			case "wrong payer":
				msg["creator"] = "different"
			case "success":
				result["code"] = 0
			case "missing events":
				delete(result, "events")
			case "future height":
				result["height"] = "300001"
			}
			w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/cosmos/tx/v1beta1/txs/"+hash {
					t.Fatalf("unexpected lookup %s", r.URL)
				}
				out := httptest.NewRecorder()
				if h.head < proofAt {
					out.WriteHeader(404)
					return out.Result(), nil
				}
				if tc != "wrong response height" {
					out.Header().Set("x-cosmos-block-height", fmt.Sprint(h.head))
				}
				json.NewEncoder(out).Encode(map[string]any{"tx_response": result, "tx": tx})
				return out.Result(), nil
			})
			for _, head := range heads {
				h.head = head
				if err := w.reconcile(ctx, &s, h); err != nil {
					t.Fatal(err)
				}
				if (tc == "confirmed" || counted || tc == "at debit deadline") && head == heads[len(heads)-1] {
					if s.Pending != "" || s.Reservation != 0 || s.QuotaHeld || s.Use[j.Model] != (usage{Refused: 1}) || s.Questions != 0 || j.Cost == nil || *j.Cost != 0 {
						t.Fatalf("confirmed unpaid refusal still occupies worker or quota: %+v", s)
					}
				} else if s.Pending != j.JobID || s.Reservation == 0 || s.QuotaHeld == counted || j.Cost != nil {
					t.Fatalf("released uncertain refusal at %d: %+v", head, s)
				}
			}
		})
	}
}

func TestFailedOpeningWithGasReleasesWorker(t *testing.T) {
	hash := strings.Repeat("C", 64)
	body := fmt.Sprintf(`{"error":{"code":"opening_refused"},"workload":{"opening_refused":true,"chain_code":5,"debit_hashes":[%q],"open_until_height":42,"debit_until_height":42}}`, hash)
	for _, tc := range []string{"confirmed", "at debit deadline", "unknown with hash", "different hash", "different code", "ambiguous gateway status", "indexed escrow", "extra spend", "partial index", "unconfirmed height"} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			reply, status := body, 409
			if tc == "unknown with hash" {
				reply = fmt.Sprintf(`{"workload":{"opening_unknown":true,"debit_hashes":[%q],"open_until_height":42,"debit_until_height":42}}`, hash)
				status = 502
			}
			if tc == "ambiguous gateway status" {
				status = 200
			}
			w, _, dir := stepSetup(t, "10000", reply, status)
			w.cfg.gas, w.cfg.jobMax = 7, 128
			if _, err := w.step(ctx); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "state.json")
			s, err := loadState(path)
			if err != nil || s.Pending == "" {
				t.Fatal("missing initial reservation", err)
			}
			id, model, reserved := s.Pending, s.Active.Model, s.Reservation
			w.cfg.floor = 10000 // Reconcile without dispatching the next question.
			code, indexedHash := 5, hash
			if tc == "different hash" || tc == "indexed escrow" {
				indexedHash = strings.Repeat("A", 64)
			}
			if tc == "different code" {
				code = 11
			}
			spend := func(amount int) map[string]any {
				return map[string]any{"type": "coin_spent", "attributes": []map[string]string{{"key": "spender", "value": testAddress}, {"key": "amount", "value": fmt.Sprintf("%dudndr", amount)}}}
			}
			events := []any{spend(7)}
			if tc == "indexed escrow" || tc == "extra spend" {
				events = append(events, spend(100))
			}
			if tc == "indexed escrow" {
				code = 0 // A different opening for this job succeeded and funded escrow.
			}
			msg := map[string]string{"@type": "/dendra.jobs.v1.MsgOpenJob", "creator": testAddress, "job_id": id, "fee": "100"}
			signer := map[string]any{"public_key": fixtureKey, "sequence": "0"}
			result := map[string]any{"txhash": indexedHash, "height": "42", "code": code, "timestamp": "2026-12-01T11:00:00Z", "events": events,
				"tx": map[string]any{"body": map[string]any{"messages": []any{msg}}, "auth_info": map[string]any{"signer_infos": []any{signer}}}}
			heads := []int64{300000, 300000}
			if tc == "at debit deadline" {
				heads = []int64{42, 43}
			}
			var head int64
			base := w.http.Transport
			w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
				switch {
				case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
					fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":"2026-12-01T12:00:00Z"}}}`, head)
				case strings.Contains(r.URL.Path, "/account_info/"):
					json.NewEncoder(out).Encode(map[string]any{"info": map[string]any{"address": testAddress, "sequence": "1", "pub_key": fixtureKey}})
				case strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent.spender="):
					if tc == "unconfirmed height" {
						out.Header().Del("x-cosmos-block-height")
					}
					if tc == "partial index" {
						fmt.Fprint(out, `{"total":"1","tx_responses":null}`)
						break
					}
					raw, _ := json.Marshal(map[string]any{"total": "1", "tx_responses": []any{result}})
					fmt.Fprint(out, searched(t, r, string(raw)))
				case r.URL.Path == "/dendra/jobs/v1/job/"+id:
					fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"fee":"100","state":"open"}}`, id, testAddress)
				case strings.HasSuffix(r.URL.Path, "/commit"):
					fmt.Fprint(out, `{"pagination":{},"commit":[]}`)
				default:
					return base.RoundTrip(r)
				}
				return out.Result(), nil
			})
			for _, head = range heads {
				_, err := w.step(ctx)
				if failedRead := tc == "partial index" || tc == "unconfirmed height"; (err != nil) != failedRead {
					t.Fatalf("unexpected reconciliation result: %v", err)
				}
				s, err = loadState(path)
				if err != nil {
					t.Fatal(err)
				}
				if tc == "at debit deadline" && head == 42 {
					if s.Pending != id || s.Reservation != reserved || s.Active.Cost != nil || len(s.Active.Debits) != 1 || s.Spent != 7 || s.DaySpent != 7 {
						t.Fatalf("expected a held reservation with indexed gas at head %d: %+v", head, s)
					}
					continue
				}
				if tc != "confirmed" && tc != "unknown with hash" && tc != "at debit deadline" {
					if s.Pending != id || s.Reservation != reserved || s.Active.Cost != nil {
						t.Fatalf("released ambiguous opening: %+v", s)
					}
					continue
				}
				if s.Pending != "" || s.Reservation != 0 || s.QuotaHeld || s.Questions != 0 || s.Use[model] != (usage{Reserved: 7, Refused: 1}) || s.DaySpent != 7 || s.Spent != 7 {
					t.Fatalf("failed opening still holds quota or has incorrect gas spend: %+v", s)
				}
				raw, err := os.ReadFile(filepath.Join(dir, "fixture-observation.json"))
				if err != nil {
					t.Fatal(err)
				}
				var j workloadobs.Job
				if err := json.Unmarshal(raw, &j); err != nil || j.JobID != id || j.Cost == nil || *j.Cost != 7 || j.Escrow != nil || len(j.Debits) != 1 || j.Debits[0].Amount != 7 {
					t.Fatalf("incorrect final gas observation: %+v, %v", j, err)
				}
			}
		})
	}
}
