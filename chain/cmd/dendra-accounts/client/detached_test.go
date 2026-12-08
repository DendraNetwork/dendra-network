package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

const otherLateJobID = "wbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func detachedWorker(t *testing.T) *unservedWorkerFixture {
	t.Helper()
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency, f.height = 0, 160
	if _, err := f.w.step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.height, f.commit = 180, true
	return f
}

func lateCheckpoint(t *testing.T, f *unservedWorkerFixture) (state, history) {
	t.Helper()
	s, err := loadState(f.path)
	if err != nil || s.Detached[f.id] == nil {
		t.Fatalf("load detached job: %v", err)
	}
	h, err := f.w.debits(t.Context(), s.Day, f.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.observe(s.Day, h); err != nil {
		t.Fatal(err)
	}
	return s, h
}

func watchLateSettlement(f *unservedWorkerFixture, reply func(*http.Request) *http.Response) {
	base := f.w.http.Transport
	f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/settle") {
			return reply(r), nil
		}
		return base.RoundTrip(r)
	})
}

func lateResponse(status int, body string) *http.Response {
	out := httptest.NewRecorder()
	out.WriteHeader(status)
	out.Body.WriteString(body)
	return out.Result()
}

func latePay(t *testing.T, f *unservedWorkerFixture, s *state, h history, balance int64) bool {
	t.Helper()
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	sent, err := f.w.payDetached(t.Context(), s, h, balance, f.path)
	if err != nil {
		t.Fatal(err)
	}
	return sent
}

func TestLateSettlementKeepsAnotherWorkersReservation(t *testing.T) {
	f := detachedWorker(t)
	s, h := lateCheckpoint(t, f)
	other := *s.Detached[f.id]
	other.JobID = otherLateJobID
	const reservation = int64(104)
	watchLateSettlement(f, func(*http.Request) *http.Response {
		if !f.w.mu.TryLock() {
			t.Error("another worker could not acquire the lock during settlement")
			return lateResponse(http.StatusAccepted, "")
		}
		defer f.w.mu.Unlock()
		worker, err := loadWorker(f.path, 1)
		if err != nil {
			t.Error(err)
			return lateResponse(http.StatusAccepted, "")
		}
		worker.Active, worker.Pending, worker.Reservation = &other, other.JobID, reservation
		if err := saveState(f.path, worker); err != nil {
			t.Error(err)
		}
		return lateResponse(http.StatusAccepted, "")
	})
	if !latePay(t, f, &s, h, 10000) {
		t.Fatal("eligible settlement was not sent")
	}
	worker, err := loadWorker(f.path, 1)
	if err != nil || worker.Pending != other.JobID || worker.Reservation != reservation {
		t.Fatalf("settlement lost the other worker's reservation: %+v, %v", worker.jobSlot, err)
	}
}

func TestLateSettlementBudgetIncludesGasInFlight(t *testing.T) {
	for _, tc := range []struct {
		name string
		held int64
		cap  string
	}{
		{"daily", 0, "daily"},
		{"lifetime", 0, "lifetime"},
		{"balance", 0, "balance"},
		{"daily_with_held_gas", 1, "daily"},
		{"lifetime_with_held_gas", 1, "lifetime"},
		{"balance_with_held_gas", 1, "balance"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := detachedWorker(t)
			s, h := lateCheckpoint(t, f)
			f.w.cfg.concurrency = 8
			if tc.held > 0 {
				other := *s.Detached[f.id]
				other.JobID = otherLateJobID
				s.Detached[other.JobID] = &other
				s.Late = map[string]lateAttempt{other.JobID: {Attempts: 1, Gas: tc.held, Until: h.head, Next: h.head + 2}}
			}
			balance := int64(10000)
			var available *int64
			switch tc.cap {
			case "daily":
				f.w.cfg.dayBudget = s.DaySpent + tc.held
				available = &f.w.cfg.dayBudget
			case "lifetime":
				f.w.cfg.total = s.Spent + tc.held
				available = &f.w.cfg.total
			case "balance":
				balance = f.w.cfg.floor + tc.held
				available = &balance
			}
			calls := 0
			watchLateSettlement(f, func(*http.Request) *http.Response {
				calls++
				return lateResponse(http.StatusAccepted, "")
			})
			if latePay(t, f, &s, h, balance) || calls != 0 {
				t.Fatal("sent a late settlement that exceeded the cap")
			}
			*available += f.w.cfg.gas
			if !latePay(t, f, &s, h, balance) || calls != 1 {
				t.Fatal("refused a late settlement whose gas exactly fit the cap")
			}
		})
	}
}

func TestLateSettlementRechecksIndexedSpend(t *testing.T) {
	f := detachedWorker(t)
	f.height = 189
	s, h := lateCheckpoint(t, f)
	base := f.w.http.Transport
	f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(r)
		if strings.HasSuffix(r.URL.Path, "/commit") {
			f.height, f.otherOpening = 190, otherLateJobID
		}
		return resp, err
	})
	watchLateSettlement(f, func(*http.Request) *http.Response {
		t.Error("settlement sent with an older spend snapshot")
		return lateResponse(http.StatusAccepted, "")
	})
	if latePay(t, f, &s, h, 10000) {
		t.Fatal("authorized settlement after another opening was indexed")
	}
	fresh, err := f.w.debits(t.Context(), s.Day, f.id)
	if err != nil || fresh.total <= h.total || fresh.indexed.Openings[f.id] != h.indexed.Openings[f.id] {
		t.Fatalf("fixture did not advance spend while keeping the same opening: total=%d, error=%v", fresh.total, err)
	}
}

func TestLateSettlementAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                string
		attempts, workers   int
		legacy, held        bool
		heldLegacy          bool
		runningLegacy       bool
		declaration, closed bool
		want                bool
	}{
		{name: "eligible", attempts: maxLateReads - 1, workers: 4, want: true},
		{name: "concurrency_limit", workers: 4, held: true},
		{name: "attempt_limit", attempts: maxLateReads, workers: 4},
		{name: "declaration_window", workers: 4, declaration: true},
		{name: "paid_opening", workers: 4, closed: true},
		{name: "legacy_window", attempts: 1, workers: 8, legacy: true, held: true, heldLegacy: true},
		{name: "legacy_request_still_running", attempts: 1, workers: 8, legacy: true, runningLegacy: true},
		{name: "legacy_with_spare_capacity", attempts: 1, workers: 8, legacy: true, held: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := detachedWorker(t)
			s, h := lateCheckpoint(t, f)
			f.w.cfg.concurrency = tc.workers
			s.Late = map[string]lateAttempt{}
			if tc.attempts > 0 {
				s.Late[f.id] = lateAttempt{Attempts: tc.attempts, Gas: 1, Until: h.head - 10, Next: h.head - 1, Legacy: tc.legacy}
			}
			if tc.held || tc.runningLegacy {
				other := *s.Detached[f.id]
				other.JobID = otherLateJobID
				s.Detached[other.JobID] = &other
				until := h.head
				if tc.runningLegacy {
					until--
					f.w.lateRunning = map[string]bool{other.JobID: true}
					f.w.legacyRunning = true
				}
				s.Late[other.JobID] = lateAttempt{Attempts: 1, Gas: 1, Until: until, Next: until + 2, Legacy: tc.heldLegacy || tc.runningLegacy}
			}
			if tc.declaration {
				attempt := (workloadbudget.DeclarationAttempt{}).Start(h.head - workloadbudget.DeclarationWindow)
				s.DetachedDeclarations = map[string]workloadbudget.DeclarationAttempt{f.id: attempt}
			}
			if tc.closed {
				f.jobState = "open+paid+optimistic"
			}
			calls := 0
			watchLateSettlement(f, func(*http.Request) *http.Response {
				calls++
				if !tc.want {
					t.Error("settlement request escaped the admission guard")
				}
				return lateResponse(http.StatusAccepted, "")
			})
			if sent := latePay(t, f, &s, h, 10000); sent != tc.want || (calls == 1) != tc.want {
				t.Fatalf("sent=%v, settlement requests=%d, want sent=%v", sent, calls, tc.want)
			}
		})
	}
}

func TestLateSettlementRequiresOldAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		cutoff     int64
		want       bool
	}{
		{"old_job", `{"status":"acknowledged"}`, 40, true},
		{"closed_journal", `{"status":"acknowledged","closed":true}`, 40, false},
		{"new_job", `{"status":"acknowledged"}`, 39, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := detachedWorker(t)
			s, h := lateCheckpoint(t, f)
			s.LateCutoff = tc.cutoff
			watchLateSettlement(f, func(*http.Request) *http.Response {
				return lateResponse(http.StatusGone, tc.body)
			})
			if !latePay(t, f, &s, h, 10000) {
				t.Fatal("eligible settlement was not sent")
			}
			s, err := loadState(f.path)
			if a := s.Late[f.id]; err != nil || a.Attempts != 1 || a.Legacy != tc.want {
				t.Fatalf("saved attempt=%+v, want legacy=%t, error=%v", a, tc.want, err)
			}
		})
	}
}

func TestLateSettlementClosesAfterSigningWindow(t *testing.T) {
	f := detachedWorker(t)
	f.height = 191
	s, h := lateCheckpoint(t, f)
	s.Late = map[string]lateAttempt{f.id: {Attempts: 1, Gas: 1, Until: h.head, Next: h.head + 2, Legacy: true}}
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
	f.settlement = true
	for _, wantPaid := range []int{0, 1} {
		if _, err := f.w.step(t.Context()); err != nil {
			t.Fatal(err)
		}
		got, err := loadState(f.path)
		_, held := got.Late[f.id]
		wantHeld := wantPaid == 0
		if err != nil || held != wantHeld || (got.Detached[f.id] != nil) != wantHeld || got.Paid["text-8gb"] != wantPaid {
			t.Fatalf("height %d: gas held=%v, detached=%v, paid=%v, error=%v", f.height, held, got.Detached[f.id] != nil, got.Paid, err)
		}
		f.height++
	}
}

func TestLateCutoffSurvivesRestart(t *testing.T) {
	f := detachedWorker(t)
	s, _ := lateCheckpoint(t, f)
	s.LateCutoff = 0
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
	f.commit = false
	cutoff := f.height
	for range 2 {
		if _, err := restartDriver(f.w).step(t.Context()); err != nil {
			t.Fatal(err)
		}
		s, err := loadState(f.path)
		if err != nil || s.LateCutoff != cutoff {
			t.Fatalf("height %d: legacy cutoff=%d, want %d, error=%v", f.height, s.LateCutoff, cutoff, err)
		}
		f.height++
	}
}

func TestLegacySlotAcknowledgementRespectsDetachedJournal(t *testing.T) {
	for _, queued := range []bool{false, true} {
		t.Run(fmt.Sprint("queued_", queued), func(t *testing.T) {
			f := detachedWorker(t)
			s, _ := lateCheckpoint(t, f)
			f.commit = false
			generation := s.Detached[f.id].Journal
			if queued {
				delete(s.Detached, f.id)
				s.DetachedAcks = map[string]string{f.id: generation}
			}
			s.Ack, s.Journal = f.id, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			if err := saveState(f.path, s); err != nil {
				t.Fatal(err)
			}
			base := f.w.http.Transport
			var acks []string
			f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/ack") {
					acks = append(acks, r.Header.Get("X-Dendra-Journal"))
					return lateResponse(http.StatusOK, ""), nil
				}
				return base.RoundTrip(r)
			})
			if _, err := f.w.step(t.Context()); err != nil {
				t.Fatal(err)
			}
			got, err := loadState(f.path)
			if err != nil || got.Ack != "" || got.DetachedAcks[f.id] != "" {
				t.Fatalf("obsolete acknowledgement still checkpointed: slot=%q, detached=%v, error=%v", got.Ack, got.DetachedAcks, err)
			}
			if queued && (len(acks) != 1 || acks[0] != generation) || !queued && len(acks) != 0 {
				t.Fatalf("unexpected acknowledgements: %v", acks)
			}
		})
	}
}

func TestDetachedPaymentRestartsAndCreditsOnce(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprint("legacy_", legacy), func(t *testing.T) {
			f := setupUnservedWorker(t)
			f.w.cfg.concurrency = 0
			f.height = 160
			if legacy {
				s, err := loadState(f.path)
				if err != nil {
					t.Fatal(err)
				}
				s.LateCutoff = 0
				if err := saveState(f.path, s); err != nil {
					t.Fatal(err)
				}
			}
			base := f.w.http.Transport
			var sends, acks, answerReads int
			var observed *workloadobs.Job
			f.w.put = func(_ context.Context, j *workloadobs.Job) error {
				observed = j
				return nil
			}
			f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				out := httptest.NewRecorder()
				switch {
				case strings.HasSuffix(r.URL.Path, "/settle"):
					sends++
					s, err := loadState(f.path)
					if err != nil || s.Late[f.id].Gas != 1 || r.Header.Get("X-Dendra-Gas") != "1" {
						t.Fatalf("settlement has no durable gas allowance: %+v %v", s.Late, err)
					}
					if legacy && sends == 1 {
						out.WriteHeader(410)
						fmt.Fprint(out, `{"status":"acknowledged"}`)
						break
					}
					if legacy && (r.Header.Get("X-Dendra-Legacy-Cutoff") == "" || r.Header.Get("X-Dendra-Opening-Hash") != fmt.Sprintf("%064X", 1)) {
						t.Fatal("legacy authorization lost its indexed opening or fixed cutoff")
					}
					return nil, fmt.Errorf("lost reply after broadcast")
				case strings.HasSuffix(r.URL.Path, "/ack"):
					acks++
				case strings.HasSuffix(r.URL.Path, "/reconcile") && r.Header.Get("X-Dendra-Read-Only") == "1":
					answerReads++
					if answerReads == 1 {
						out.WriteHeader(http.StatusServiceUnavailable)
						break
					}
					fmt.Fprintf(out, `{"model":"m","dendra":{"job_id":%q},"workload":{"job_id":%q,"miner_id":"miner","open_until_height":41},"choices":[{"message":{"content":"real answer"}}]}`, f.id, f.id)
				default:
					return base.RoundTrip(r)
				}
				return out.Result(), nil
			})
			turn := func() state {
				t.Helper()
				if _, err := restartDriver(f.w).step(t.Context()); err != nil {
					t.Fatal(err)
				}
				s, err := loadState(f.path)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			turn()
			f.height, f.commit = 180, true
			turn()
			if legacy {
				f.height = 183
				turn()
				if sends != 1 {
					t.Fatal("late recovery ignored its checkpointed delay")
				}
				f.height = 190
				turn()
			}
			f.height, f.settlement = 195, true
			if !legacy {
				s := turn()
				if s.Detached[f.id] == nil || s.Paid["text-8gb"] != 1 || s.Use["m"].Reserved != 102 || acks != 0 {
					t.Fatalf("journal outage delayed accounting or caused acknowledgement: %+v, acks=%d", s, acks)
				}
			}
			for range 2 {
				s := turn()
				if s.Detached[f.id] != nil || s.Paid["text-8gb"] != 1 || s.Questions != 1 || s.Spent != 102 ||
					s.Use["m"].Reserved != 102 || len(s.SilentQuestions) != 0 || acks != 1 {
					t.Fatalf("late settlement did not close and credit exactly once: %+v, acks=%d", s, acks)
				}
			}
			if observed == nil || observed.Stages["settle"].Height != 190 || observed.Cost == nil || *observed.Cost != 102 ||
				hasAnswer(observed) == legacy || observed.OutputTokens != nil || observed.TokensPerSecond != nil {
				t.Fatalf("incorrect late payment record: %+v", observed)
			}
			if sends != 1 && !legacy || sends != 2 && legacy {
				t.Fatalf("unexpected settlement requests: %d", sends)
			}
		})
	}
}

func TestDetachedOutageKeepsItsAttempts(t *testing.T) {
	for _, status := range []int{0, http.StatusServiceUnavailable} {
		f := setupUnservedWorker(t)
		f.w.cfg.concurrency = 0
		base := f.w.http.Transport
		sends := 0
		f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if !strings.HasSuffix(r.URL.Path, "/settle") {
				return base.RoundTrip(r)
			}
			sends++
			if status == 0 {
				return nil, fmt.Errorf("connection lost")
			}
			out := httptest.NewRecorder()
			out.WriteHeader(status)
			return out.Result(), nil
		})
		f.height = 160
		for range 2 * maxLateReads {
			if _, err := restartDriver(f.w).step(t.Context()); err != nil {
				t.Fatal(err)
			}
			f.height, f.commit = f.height+10, true
		}
		if sends <= maxLateReads {
			t.Fatalf("an outage (HTTP %d) ended the late payment after %d tries", status, sends)
		}
	}
}

func TestDetachedAcknowledgedSettlementDeferral(t *testing.T) {
	f := detachedWorker(t)
	s, h := lateCheckpoint(t, f)
	s.Late = map[string]lateAttempt{f.id: {
		Attempts: maxLateReads - 1, Gas: f.w.cfg.gas, Until: h.head - 10, Next: h.head - 1, Legacy: true,
	}}
	sends := 0
	watchLateSettlement(f, func(r *http.Request) *http.Response {
		sends++
		if got := r.Header.Get("X-Dendra-Gas"); got != fmt.Sprint(f.w.cfg.gas) {
			t.Errorf("settlement gas cap changed to %s", got)
		}
		if sends <= maxLateReads {
			return lateResponse(http.StatusAccepted, `{"status":"acknowledged settlement not sent"}`)
		}
		return lateResponse(http.StatusAccepted, `{"status":"acknowledged settlement deferred"}`)
	})
	for i := 1; i <= maxLateReads; i++ {
		if !latePay(t, f, &s, h, 10000) || sends != i {
			t.Fatalf("the late payment stopped after %d pre-signing deferrals", sends)
		}
		wantUntil := h.head + workloadbudget.SettlementBlocks
		a := s.Late[f.id]
		if a.Attempts != maxLateReads-1 || a.Until != wantUntil || a.Next != wantUntil+720 || a.Gas != f.w.cfg.gas {
			t.Fatalf("pre-signing deferral changed the retry budget or delay: %+v", a)
		}
		f.height = a.Next - 1
		s, h = lateCheckpoint(t, f)
		if latePay(t, f, &s, h, 10000) || sends != i {
			t.Fatal("retried ahead of the scheduled block")
		}
		f.height++
		s, h = lateCheckpoint(t, f)
	}
	if !latePay(t, f, &s, h, 10000) || s.Late[f.id].Attempts != maxLateReads {
		t.Fatal("an uncertain send did not use an attempt after pre-signing deferrals")
	}
}
