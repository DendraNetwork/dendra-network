package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func TestRegistryNamesInRotation(t *testing.T) {
	const next = "qwen3.8-27b-q6"
	const old = "text-24gb"
	w := workload{cfg: config{rest: "http://fixture.invalid", fee: 100}, http: workloadHTTP(roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", "41")
		if strings.HasSuffix(r.URL.Path, "/current_models") {
			fmt.Fprint(out, `{"height":"41","embedder":{"model":{"id":"vec"}},"work":[{"model":{"id":"text-24gb","kind":"MODEL_KIND_TEXT","min_mem_mb":"24576","min_job_fee_udndr":"2"}},{"model":{"id":"qwen3.8-27b-q6","kind":"MODEL_KIND_TEXT","min_mem_mb":"24576","min_job_fee_udndr":"2"}}]}`)
		} else {
			fmt.Fprint(out, `{"miner":[{"miner_id":"miner","served":[{"model_id":"vec","since_height":"1"},{"model_id":"text-24gb","since_height":"1"},{"model_id":"qwen3.8-27b-q6","since_height":"1"}]}],"pagination":{}}`)
		}
		return out.Result(), nil
	}))}
	models, _, err := w.catalog(t.Context())
	if err != nil || len(models) != 2 || models[0].ID != next || models[1].ID != old {
		t.Fatal(models, err)
	}
	s := state{Day: "2026-12-03", Use: map[string]usage{}}
	for i, m := range models {
		if m.Class != old || m.Reason != "" || len(m.Miners) != 1 {
			t.Fatal(m)
		}
		models[i].Fee = m.Floor
		s.Active = &workloadobs.Job{BudgetDay: s.Day, Model: m.ID}
		s.QuotaHeld = true
		s.countQuestion()
		if s.Use[m.ID].Turns != 1 {
			t.Fatal(s.Use)
		}
	}
	_, shares := choose(models, map[string]int{old: 1}, &s, 168, time.Date(2026, 12, 3, 22, 0, 0, 0, time.UTC))
	if shares[old].Opened != 2 {
		t.Fatalf("rotation lost a model: %+v", shares[old])
	}
	for _, id := range []string{old, next} {
		picked := rotate(t, models, id, 20)
		if picked[id] == 0 || picked[id] >= 12 {
			t.Errorf("refusing %s: %v", id, picked)
		}
	}
}

func TestReplacementReceipt(t *testing.T) {
	w := workload{now: time.Now}
	for _, tc := range []struct {
		asked, receipt string
		ok             bool
	}{
		{"text-24gb", "qwen3.8-27b-q6", true}, {"other", "qwen3.8-27b-q6", false}, {"text-24gb", "other", false}, {"", "qwen3.8-27b-q6", false},
	} {
		j := &workloadobs.Job{Model: "text-24gb", JobID: "job"}
		r := httptest.NewRecorder()
		fmt.Fprintf(r, `{"model":"qwen3.8-27b-q6","dendra":{"job_id":"job","requested_model":%q},"workload":{"job_id":"job","model":%q},"choices":[{"message":{"content":"An answer."}}]}`, tc.asked, tc.receipt)
		w.decodeReply(j, r.Result())
		if (j.Answer != nil) != tc.ok || j.Model != "text-24gb" {
			t.Errorf("%+v: %v %s", tc, j.Answer, j.Error)
		}
	}
}
