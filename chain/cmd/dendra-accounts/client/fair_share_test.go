package main

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

// fleet lists the registered and online miners of each class.
func fleet(sizes map[string][2]int) ([]candidate, map[string]bool) {
	var models []candidate
	online := map[string]bool{}
	for _, class := range slices.Sorted(maps.Keys(sizes)) {
		m := candidate{ID: class, Class: class, Kind: "text", Fee: 2}
		for i := range sizes[class][0] {
			id := fmt.Sprintf("%s-%d", class, i)
			m.Miners = append(m.Miners, id)
			if i < sizes[class][1] {
				online[id] = true
			}
		}
		models = append(models, m)
	}
	return models, online
}

// Every online miner gets the same number of jobs, whatever its class and however many of its class are off.
func TestOnlineMinersShareTheJobsEqually(t *testing.T) {
	sizes := map[string][2]int{"text-8gb": {23, 12}, "text-12gb": {27, 2}, "text-24gb": {5, 1}, "text-32gb": {14, 10}, "text-48gb": {2, 1}, "text-64gb": {3, 0}}
	models, online := fleet(sizes)
	weights := keepOnline(models, online)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	s := state{Day: now.Format(time.DateOnly), Use: map[string]usage{}}
	for i := range 260 {
		m, _ := choose(models, weights, &s, 168, now)
		if m == nil {
			t.Fatalf("no class chosen at draw %d: %v", i, s.Use)
		}
		u := s.Use[m.ID]
		u.Turns++
		u.Reserved += m.Fee
		s.Use[m.ID] = u
		s.creditPayment(s.Day, m.Class)
	}
	for class, n := range sizes {
		if got, want := s.Paid[class], 10*n[1]; got != want {
			t.Errorf("%s: %d jobs for %d online miners, want %d", class, got, n[1], want)
		}
	}
}

func TestSelectionCountsInFlightAcrossMidnight(t *testing.T) {
	now := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	s := state{
		Day: "2026-12-06",
		Slots: map[int]jobSlot{
			0: {Pending: "w1", QuotaHeld: true, Active: &workloadobs.Job{Class: "text-12gb", BudgetDay: "2026-12-06"}},
		},
	}
	models, online := fleet(map[string][2]int{"text-12gb": {1, 1}, "text-8gb": {2, 2}})
	s.creditPayment(s.Day, "text-8gb")
	s.creditPayment(s.Day, "text-8gb")
	if err := s.observe(now.Format(time.DateOnly), history{}); err != nil {
		t.Fatal(err)
	}
	m, shares := choose(models, keepOnline(models, online), &s, 1, now)
	if m == nil || m.Class != "text-8gb" || shares["text-8gb"].Paid != 0 ||
		shares["text-12gb"].InFlight != 1 || shares["text-12gb"].Opened != 0 {
		t.Fatalf("wrong selection at midnight: selected %v, shares %+v, %+v", m, shares["text-8gb"], shares["text-12gb"])
	}
	delete(s.Slots, 0)
	s.creditPayment(s.Day, "text-12gb")
	m, shares = choose(models, keepOnline(models, online), &s, 1, now)
	if m == nil || m.Class != "text-8gb" || shares["text-12gb"].Paid != 1 {
		t.Fatalf("payment confirmed after midnight was not counted: %v, %+v", m, shares["text-12gb"])
	}
}

func TestDailyOpeningLimitIncludesUnansweredAndReservedJobs(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	models, online := fleet(map[string][2]int{"text-12gb": {1, 1}, "text-8gb": {1, 1}})
	weights := keepOnline(models, online)
	s := state{Version: 5, Address: testAddress, Day: now.Format(time.DateOnly), Use: map[string]usage{
		"retired": {Turns: 7}, "text-12gb": {Refused: 10},
	}, Slots: map[int]jobSlot{}}
	s.recordClass("retired", "text-12gb")
	for range 3 {
		s.creditPayment(s.Day, "text-8gb")
	}
	path := filepath.Join(t.TempDir(), "state.json")
	check := func(want string, opened int) {
		t.Helper()
		if err := saveState(path, s); err != nil {
			t.Fatal(err)
		}
		restarted, err := loadWorker(path, 1)
		if err != nil {
			t.Fatal(err)
		}
		m, shares := choose(models, weights, &restarted, 4, now)
		a := shares["text-12gb"]
		if m == nil || m.Class != want || a.Opened != opened || a.Paid != 0 || shares["text-8gb"].Paid != 3 {
			t.Fatalf("want %s with %d openings for text-12gb, got %v and %+v", want, opened, m, a)
		}
	}
	check("text-12gb", 7)
	job := &workloadobs.Job{BudgetDay: s.Day, JobID: "w1", Model: "text-12gb", Class: "text-12gb", Fee: 2, Stages: map[string]workloadobs.Stage{}}
	s.Slots[0] = jobSlot{Pending: job.JobID, Active: job, Reservation: 2, QuotaHeld: true}
	check("text-8gb", 8)

	// A refused dispatch releases its place. A silent, successfully opened job uses it up.
	delete(s.Slots, 0)
	check("text-12gb", 7)
	s.Use["text-12gb"] = usage{Turns: 1, Refused: 10}
	check("text-8gb", 8)
}

// A class whose answers are slow keeps to one job per online miner, and a fast one stops at its daily target.
func TestSlowClassLeavesWorkersToTheOthers(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	models, online := fleet(map[string][2]int{"text-32gb": {2, 2}, "text-8gb": {1, 1}})
	weights := keepOnline(models, online)
	s := state{Day: now.Format(time.DateOnly), Use: map[string]usage{}, Slots: map[int]jobSlot{}}
	for range 5 {
		s.creditPayment(s.Day, "text-8gb")
	}
	pick := func() string {
		m, _ := choose(models, weights, &s, 6, now)
		if m == nil {
			return ""
		}
		return m.Class
	}
	for i, want := range []string{"text-32gb", "text-32gb", "text-8gb"} {
		if got := pick(); got != want {
			t.Fatalf("draw %d: got %q, want %q", i, got, want)
		}
		s.Slots[i] = jobSlot{Pending: fmt.Sprint(i), Active: &workloadobs.Job{Class: want, BudgetDay: s.Day}}
	}
	if got := pick(); got != "" {
		t.Fatalf("%q got more jobs than its online miners can answer", got)
	}
	delete(s.Slots, 2)
	s.creditPayment(s.Day, "text-8gb")
	if got := pick(); got != "" {
		t.Fatalf("%q went past its daily target", got)
	}
}

func TestChoiceFollowsOnlineMinerCount(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	s := state{Day: now.Format(time.DateOnly)}
	for range 3 {
		s.creditPayment(s.Day, "text-8gb")
	}
	for range 2 {
		s.creditPayment(s.Day, "text-12gb")
	}
	for _, tc := range []struct {
		online int
		want   string
	}{{2, "text-8gb"}, {1, "text-12gb"}, {2, "text-8gb"}} {
		models, online := fleet(map[string][2]int{"text-12gb": {1, 1}, "text-8gb": {2, tc.online}})
		m, shares := choose(models, keepOnline(models, online), &s, 168, now)
		if m == nil || m.Class != tc.want || shares["text-8gb"].Paid != 3 {
			t.Fatalf("with %d online, want %s and the same paid count, got %v %+v", tc.online, tc.want, m, shares["text-8gb"])
		}
	}
}

// A worker's step sends its question to a class with a miner online, not to one whose miner is registered and off.
func TestStepPassesOverAClassWithNoMinerOnline(t *testing.T) {
	w, g, _ := stepSetup(t, "10000", measuredAnswer, 200)
	base := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/current_models"):
			model := `{"model":{"id":"%s","kind":"MODEL_KIND_TEXT","min_mem_mb":"%d","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1","min_job_fee_udndr":"100"}}`
			fmt.Fprintf(out, `{"height":"41","embedder":{"model":{"id":"vec"}},"work":[`+model+`,`+model+`,`+model+`]}`, "a", 12288, "m", 8192, "z", 49152)
		case strings.HasSuffix(r.URL.Path, "/miner"):
			row := `{"miner_id":"%s","served":[{"model_id":"%s","since_height":"1"},{"model_id":"vec","since_height":"1"}]}`
			fmt.Fprintf(out, `{"miner":[`+row+`,`+row+`,`+row+`],"pagination":{}}`, "dendra1off", "a", "dendra1miner", "m", "dendra1gone", "z")
		default:
			return base.RoundTrip(r)
		}
		return out.Result(), nil
	})
	if sent, err := w.step(context.Background()); err != nil || !sent || g.calls.Load() != 1 {
		t.Fatalf("sent %v, err %v, calls %d", sent, err, g.calls.Load())
	}
	if got := g.body.Load().(map[string]any)["model"]; got != "m" {
		t.Fatalf("the question went to %v, the only model with a miner online is m", got)
	}
}

func TestRecentDetachedJobCountsTowardClassTarget(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.w.cfg.concurrency, f.w.cfg.jobsPerMiner = 1, 1
	f.height = 760
	if sent, err := restartDriver(f.w).step(t.Context()); err != nil || sent {
		t.Fatalf("recent detached job left a place under the class target: sent=%v, error=%v", sent, err)
	}
	f.height = 761
	if sent, err := restartDriver(f.w).step(t.Context()); err != nil || !sent {
		t.Fatalf("detached job held the class after 720 blocks: sent=%v, error=%v", sent, err)
	}
}

func TestDetachedLoadChangesRatioAndCombinedCap(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	models, online := fleet(map[string][2]int{"text-12gb": {1, 1}, "text-8gb": {1, 1}})
	weights := keepOnline(models, online)
	s := state{Day: now.Format(time.DateOnly), detachedLoad: map[string]int{"text-12gb": 1}}
	m, shares := choose(models, weights, &s, 10, now)
	if m == nil || m.Class != "text-8gb" || shares["text-12gb"].InFlight != 1 {
		t.Fatalf("detached job was absent from the per-miner ratio: %v, %+v", m, shares["text-12gb"])
	}
	s.creditPayment(s.Day, "text-8gb")
	s.creditPayment(s.Day, "text-8gb")
	m, _ = choose(models, weights, &s, 10, now)
	if m == nil || m.Class != "text-12gb" {
		t.Fatal("one detached job must leave one active place")
	}
	s.detachedLoad["text-12gb"]++
	m, _ = choose(models, weights, &s, 10, now)
	if m == nil || m.Class != "text-8gb" {
		t.Fatal("two detached jobs must fill the combined cap")
	}
}

func TestDetachedCommitFreesClassPressure(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.w.cfg.concurrency, f.w.cfg.jobsPerMiner = 1, 1
	f.height, f.commit, f.committer = 161, true, "other"
	if sent, err := restartDriver(f.w).step(t.Context()); err != nil || !sent {
		t.Fatalf("committed detached job held a class place: sent=%v, error=%v", sent, err)
	}
}
