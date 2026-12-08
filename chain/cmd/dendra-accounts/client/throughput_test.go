package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestThroughputSettings(t *testing.T) {
	m := goodEnv(t)
	for k, v := range map[string]string{"DENDRA_WORKLOAD_INTERVAL_SECONDS": "1", "DENDRA_WORKLOAD_MAX_QUESTIONS_PER_DAY": "86400", "DENDRA_WORKLOAD_CONCURRENCY": "32", "DENDRA_WORKLOAD_MIN_TOKENS": "1024", "DENDRA_WORKLOAD_MAX_TOKENS": "4096", "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR": "200000000", "DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "10000000000"} {
		m[k] = v
	}
	if _, err := loadConfig(envOf(m)); err != nil {
		t.Error(err)
	}
	for k, v := range map[string]string{"DENDRA_WORKLOAD_INTERVAL_SECONDS": "86401", "DENDRA_WORKLOAD_MAX_QUESTIONS_PER_DAY": "2764801", "DENDRA_WORKLOAD_CONCURRENCY": "33", "DENDRA_WORKLOAD_MIN_TOKENS": "4097", "DENDRA_WORKLOAD_MAX_TOKENS": "4097", "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR": "200000001", "DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "10000000001"} {
		prev := m[k]
		m[k] = v
		if _, err := loadConfig(envOf(m)); err == nil {
			t.Errorf("accepted %s=%s", k, v)
		}
		m[k] = prev
	}
}

func TestUnreadableCapsStopWork(t *testing.T) {
	for _, key := range []string{"DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR", "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"} {
		for _, v := range []string{"", "nan"} {
			m := goodEnv(t)
			m[key] = v
			if _, err := loadConfig(envOf(m)); err == nil {
				t.Errorf("started with %s=%q", key, v)
			}
		}
	}
}

// Hold each admitted HTTP request open until all competing workers made their decision.
func TestParallelAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                string
		active, want        int
		day, total, balance int64
	}{
		{"recent distinct proofs", 2, 2, 10000, 10000, 10000}, {"failed presence read", -1, 0, 10000, 10000, 10000},
		{"failed proof index", -2, 0, 10000, 10000, 10000},
		{"proven empty", 0, 0, 10000, 10000, 10000}, {"daily", 8, 3, 300, 10000, 10000},
		{"total", 8, 3, 10000, 300, 10000}, {"spendable balance", 8, 3, 10000, 10000, 800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _, _ := stepSetup(t, fmt.Sprint(tc.balance), goodAnswer, 200)
			w.cfg.concurrency = 8
			w.cfg.dayBudget, w.cfg.total = tc.day, tc.total
			base := w.http.Transport
			var balances atomic.Int32
			entered := make(chan bool, 8)
			release := make(chan struct{})
			done := make(chan error, 8)
			start := make(chan struct{})
			w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				switch {
				case strings.HasSuffix(r.URL.Path, "/miner"):
					out.Header().Set("x-cosmos-block-height", "41")
					var miners []string
					for i := 0; i < 8; i++ {
						miners = append(miners, fmt.Sprintf(`{"miner_id":"miner-%d","served":[{"model_id":"vec","since_height":"1"},{"model_id":"m","since_height":"1"}]}`, i))
					}
					fmt.Fprintf(out, `{"miner":[%s],"pagination":{}}`, strings.Join(miners, ","))
				case strings.HasSuffix(r.URL.Path, "/avail_challenge"):
					out.Header().Set("x-cosmos-block-height", "41")
					if tc.active == -1 {
						out.WriteHeader(503)
					} else {
						fmt.Fprint(out, `{"epoch":"4","avail_epoch_blocks":"10"}`)
					}
				case strings.HasSuffix(r.URL.Path, "/txs") && strings.Contains(r.URL.Query().Get("query"), "MsgProveAvailability"):
					if tc.active == -2 {
						out.WriteHeader(503)
						break
					}
					q := r.URL.Query().Get("query")
					if !strings.Contains(q, "tx.height >= 30") || !strings.Contains(q, "tx.height <= 41") {
						t.Errorf("wrong proof window %q", q)
					}
					rows := []string{`{"height":"40","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":"deregistered"}]}}}`}
					for i := 0; i < tc.active; i++ {
						row := fmt.Sprintf(`{"height":"40","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":"miner-%d"}]}}}`, i)
						rows = append(rows, row, row)
					}
					rows = append(rows, `{"height":"40","code":3,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":"refused"}]}}}`)
					fmt.Fprintf(out, `{"total":"%d","tx_responses":[%s]}`, len(rows), strings.Join(rows, ","))
				case strings.Contains(r.URL.Path, "/balances/"):
					balances.Add(1)
					return base.RoundTrip(r)
				case strings.HasSuffix(r.URL.Path, "/completions"):
					entered <- true
					<-release
					return base.RoundTrip(r)
				default:
					return base.RoundTrip(r)
				}
				return out.Result(), nil
			})
			for i := 0; i < 8; i++ {
				go func() { <-start; _, err := w.stepLocked(context.Background(), i); done <- err }()
			}
			close(start)
			admitted, finished := 0, 0
			timeout := time.After(30 * time.Second)
			for admitted+finished < 8 {
				select {
				case <-entered:
					admitted++
				case err := <-done:
					finished++
					if err != nil {
						t.Error(err)
					}
				case <-timeout:
					close(release)
					t.Fatal("workers did not make concurrent decisions")
				}
			}
			close(release)
			for ; finished < 8; finished++ {
				if err := <-done; err != nil {
					t.Error(err)
				}
			}
			if admitted != tc.want || int(balances.Load()) < admitted {
				t.Fatalf("admitted %d, want %d, balance reads %d", admitted, tc.want, balances.Load())
			}
			if tc.active < 0 {
				status, err := os.ReadFile(filepath.Join(w.cfg.dataDir, "status.json"))
				if err != nil || !strings.Contains(string(status), "cannot verify active miners") {
					t.Fatalf("unreported presence failure: %s (%v)", status, err)
				}
			}
		})
	}
}

func TestResponseLengthQuote(t *testing.T) {
	w, g, _ := stepSetup(t, "100000", goodAnswer, 200)
	w.cfg.minTokens, w.cfg.maxTokens = 1023, 1024
	w.cfg.targetPercent = 1
	w.cfg.dayBudget, w.cfg.fee, w.cfg.jobMax = 100000, 10000, 10000
	base := w.http.Transport
	var quote int64
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/current_models") {
			out := httptest.NewRecorder()
			fmt.Fprint(out, `{"height":"41","embedder":{"model":{"id":"vec"}},"work":[{"model":{"id":"m","kind":"MODEL_KIND_TEXT","min_mem_mb":"8192","min_job_fee_udndr":"100","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"2000000"}}]}`)
			return out.Result(), nil
		}
		if strings.HasSuffix(r.URL.Path, "/completions") {
			fmt.Sscan(r.Header.Get("X-Dendra-Fee"), &quote)
		}
		return base.RoundTrip(r)
	})
	if sent, err := w.step(context.Background()); err != nil || !sent {
		t.Fatal(sent, err)
	}
	n := int64(g.body.Load().(map[string]any)["max_tokens"].(float64))
	if n < 1023 || n > 1024 || quote != 1+2*n {
		t.Fatalf("length=%d quote=%d", n, quote)
	}
}

func TestLargeQuoteWithOutstandingReserve(t *testing.T) {
	w := workload{cfg: config{total: 1000, dayBudget: 1000, floor: 1, questionLimit: 10}}
	s := state{Slots: map[int]jobSlot{1: {Active: &workloadobs.Job{}, Pending: "other", Reservation: 100}}}
	if why := w.decide(&s, 10000, math.MaxInt64); why == "" {
		t.Fatal("overflow admitted an unaffordable quote")
	}
}

func TestConfiguredMinimumInterval(t *testing.T) {
	env := goodEnv(t)
	env["DENDRA_WORKLOAD_MIN_INTERVAL_SECONDS"] = "10"
	env["DENDRA_WORKLOAD_INTERVAL_SECONDS"] = "9"
	if _, err := loadConfig(envOf(env)); err == nil {
		t.Fatal("interval below the configured minimum")
	}
	env["DENDRA_WORKLOAD_INTERVAL_SECONDS"] = "10"
	if _, err := loadConfig(envOf(env)); err != nil {
		t.Fatal(err)
	}
}

func TestOpenEscrowStillOccupiesWorker(t *testing.T) {
	w, _, dir := stepSetup(t, "10000", goodAnswer, 200)
	ctx := context.Background()
	if _, err := w.step(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	j := s.Active
	j.Interrupted = true
	j.DebitUntil = 42
	j.OpenUntil = 41
	j.Stages["open"] = workloadobs.Stage{Height: 40}
	if err = w.reconcile(ctx, &s, history{head: 43}); err != nil {
		t.Fatal(err)
	}
	if s.Pending != j.JobID {
		t.Fatal("unrefunded opening released the worker after the signed timeout")
	}
}

func TestSmallerLifetimeAllowance(t *testing.T) {
	env := goodEnv(t)
	env["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = "50000000"
	env["DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR"] = "300"
	cfg, err := loadConfig(envOf(env))
	if err != nil || cfg.total != 300 || cfg.dayBudget != 50000000 {
		t.Fatal("could not configure independent limits", err)
	}
}

func TestEngineMinimumOutput(t *testing.T) {
	for _, key := range []string{"DENDRA_WORKLOAD_MAX_TOKENS", "DENDRA_WORKLOAD_MIN_TOKENS"} {
		env := goodEnv(t)
		env[key] = "63"
		if _, err := loadConfig(envOf(env)); err == nil {
			t.Errorf("%s allowed a ceiling the miner would round up", key)
		}
		env[key] = "64"
		if _, err := loadConfig(envOf(env)); err != nil {
			t.Fatal(err)
		}
	}
}
func TestObservedJobRate(t *testing.T) {
	at := time.Now().UTC()
	end := at.Add(2 * time.Second)
	tokens := int64(30)
	j := workloadobs.Job{Time: at, FinishedAt: &end, OutputTokens: &tokens}
	j.RefreshDurations()
	raw, _ := json.Marshal(j)
	if !strings.Contains(string(raw), `"end_to_end_tokens_per_second":15`) || j.TokensPerSecond != nil {
		t.Fatalf("missing measured end-to-end rate: %s", raw)
	}
}
