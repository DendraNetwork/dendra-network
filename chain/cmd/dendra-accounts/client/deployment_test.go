package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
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

type unservedWorkerFixture struct {
	w                   *workload
	g                   *gateway
	path, id            string
	height              int64
	early               string
	refunded, included  bool
	settlement          bool
	otherOpening        string
	jobState, committer string
	commit, unreadable  bool
	declarations        int
	reply               func(int) int
}

func setupUnservedWorker(t *testing.T) *unservedWorkerFixture {
	t.Helper()
	w, g, dir := stepSetup(t, "10000", `{"status":"waiting for primary answer"}`, 202)
	keyJSON, err := json.Marshal(fixtureKey)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.json")
	w.cfg.dayBudget, w.cfg.total, w.cfg.gas, w.cfg.jobMax = 210, 210, 1, 104
	w.cfg.declareBlocks = 120
	ctx := context.Background()
	if _, err := w.step(ctx); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	// The live installation has a version-four paid reservation.
	s.Version = 4
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}
	id := s.Pending
	f := &unservedWorkerFixture{w: w, g: g, path: path, id: id, height: 159, early: "0"}
	base := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/params"):
			fmt.Fprintf(out, `{"params":{"job_early_expiry_blocks":%q}}`, f.early)
		case r.URL.Path == "/abci_query":
			key, _ := hex.DecodeString(strings.TrimPrefix(r.URL.Query().Get("data"), "0x"))
			var value [8]byte
			binary.BigEndian.PutUint64(value[:], 40)
			fmt.Fprintf(out, `{"result":{"response":{"code":0,"log":"","height":"%d","key":%q,"value":%q}}}`, f.height, base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(value[:]))
		case strings.HasSuffix(r.URL.Path, "/assigned_committee/"+id):
			if f.committer != "" {
				fmt.Fprintf(out, `{"members":["miner",%q]}`, f.committer)
			} else {
				fmt.Fprint(out, `{"members":["miner"]}`)
			}
		case strings.HasSuffix(r.URL.Path, "/declare"):
			if r.Header.Get("X-Dendra-Gas") != "1" || r.Header.Get("X-Dendra-Height") != fmt.Sprint(f.height) {
				t.Fatal("declaration lacks the bounded authorization", r.Header)
			}
			checkpoint, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(checkpoint), `"declaration"`) && !strings.Contains(string(checkpoint), `"unserved_declarations"`) {
				t.Fatal("declaration called before persisting its intent", err)
			}
			f.declarations++
			if status := f.reply(f.declarations); status != 0 {
				out.WriteHeader(status)
			} else {
				return nil, errors.New("declaration response lost")
			}
		case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
			fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":"2026-12-01T12:00:00Z"}}}`, f.height)
		case strings.Contains(r.URL.Path, "/account_info/"):
			sequence := 1
			if f.included || f.settlement || f.otherOpening != "" {
				sequence++
			}
			fmt.Fprintf(out, `{"info":{"address":%q,"sequence":"%d","pub_key":%s}}`, testAddress, sequence, keyJSON)
		case strings.HasSuffix(r.URL.Path, "/txs") && strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent"):
			f.writeDebits(t, r, out, keyJSON)
		case strings.HasSuffix(r.URL.Path, "/txs") && strings.Contains(r.URL.Query().Get("query"), "message.action EXISTS"):
			if f.unreadable || f.commit {
				out.WriteHeader(503)
			} else {
				fmt.Fprint(out, `{"total":"0","tx_responses":[]}`)
			}
		case strings.HasSuffix(r.URL.Path, "/commit"):
			if r.Header.Get("x-cosmos-block-height") != fmt.Sprint(f.height) || r.URL.Query().Get("pagination.key") != base64.StdEncoding.EncodeToString([]byte(id+"__miner")) && r.URL.Query().Get("pagination.key") != base64.StdEncoding.EncodeToString([]byte(id+"__")) || r.URL.Query().Get("pagination.limit") != "1" {
				t.Fatal("commit query missed its key range or height", r.URL)
			}
			if f.unreadable {
				out.WriteHeader(503)
			} else if f.commit {
				committer := f.committer
				if committer == "" {
					committer = "miner"
				}
				fmt.Fprintf(out, `{"pagination":{},"commit":[{"job_id":%q}]}`, id+"__"+committer)
			} else {
				fmt.Fprint(out, `{"pagination":{},"commit":[]}`)
			}
		case strings.HasSuffix(r.URL.Path, "/beacon/"+id):
			fmt.Fprintf(out, `{"beacon":{"job_id":%q}}`, id)
		case strings.HasSuffix(r.URL.Path, "/job/"+id):
			state := "open"
			if f.refunded {
				state += "+expired+refunded"
			}
			if f.jobState != "" {
				state = f.jobState
			}
			fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"fee":"100","state":%q}}`, id, testAddress, state)
		case strings.HasSuffix(r.URL.Path, "/reconcile"):
			out.WriteHeader(202)
			fmt.Fprint(out, `{"status":"waiting for primary answer"}`)
		default:
			return base.RoundTrip(r)
		}
		return out.Result(), nil
	})
	w.cfg.rpc = w.cfg.rest
	return f
}

func (f *unservedWorkerFixture) writeDebits(t *testing.T, r *http.Request, out http.ResponseWriter, keyJSON []byte) {
	t.Helper()
	id := f.id
	open := func(hash, height, sequence int, job string) string {
		return fmt.Sprintf(`{"txhash":"%064X","height":"%d","timestamp":"2026-12-01T11:00:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"101udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"%d"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":%q,"job_id":%q,"fee":"100"}]}}}`, hash, height, testAddress, keyJSON, sequence, testAddress, job)
	}
	opening := open(1, 40, 0, id)
	if f.settlement {
		settle := fmt.Sprintf(`{"txhash":"%064X","height":"190","timestamp":"2026-12-01T11:30:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"1udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"1"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgSettleSemantic","creator":%q,"job_id":%q}]}}}`, 2, testAddress, keyJSON, testAddress, id)
		fmt.Fprint(out, searched(t, r, fmt.Sprintf(`{"total":"2","tx_responses":[%s,%s]}`, opening, settle)))
	} else if f.included {
		declaration := fmt.Sprintf(`{"txhash":"%064X","height":"163","timestamp":"2026-12-01T11:30:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"1udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"1"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeclareUnserved","creator":%q,"job_id":%q}]}}}`, 2, testAddress, keyJSON, testAddress, id)
		fmt.Fprint(out, searched(t, r, fmt.Sprintf(`{"total":"2","tx_responses":[%s,%s]}`, opening, declaration)))
	} else if f.otherOpening != "" {
		fmt.Fprint(out, searched(t, r, fmt.Sprintf(`{"total":"2","tx_responses":[%s,%s]}`, opening, open(2, 190, 1, f.otherOpening))))
	} else {
		fmt.Fprint(out, searched(t, r, fmt.Sprintf(`{"total":"1","tx_responses":[%s]}`, opening)))
	}
}

func (f *unservedWorkerFixture) turn(t *testing.T, want int) state {
	t.Helper()
	if sent, err := restartDriver(f.w).step(t.Context()); sent || err != nil || f.declarations != want {
		t.Fatalf("height %d: sent=%v, declarations=%d (want %d), error=%v", f.height, sent, f.declarations, want, err)
	}
	s, err := loadState(f.path)
	if err != nil || s.Pending != f.id || s.Reservation != 104 || s.Spent != 101 {
		t.Fatalf("opening must remain reserved at height %d: %+v %v", f.height, s, err)
	}
	return s
}

// Replay an opening and a later end-block refund. Neither operation has a settlement receipt.
func TestUnservedWorkerRefund(t *testing.T) {
	f := setupUnservedWorker(t)
	w, g, path, id := f.w, f.g, f.path, f.id
	ctx := t.Context()
	f.reply = func(attempt int) int {
		if attempt == 1 {
			return http.StatusConflict
		}
		return http.StatusOK
	}
	var logs []string
	w.logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	f.turn(t, 0) // disabled
	f.early = "unreadable"
	f.height = 180
	f.turn(t, 0)
	f.early = "120"
	f.height = 160
	f.turn(t, 0) // first answer block was 41
	f.height++
	f.unreadable = true
	f.turn(t, 0)
	f.unreadable = false
	f.commit = true
	f.turn(t, 0)
	f.commit = false
	w.cfg.dayBudget = 101
	f.turn(t, 0)
	w.cfg.dayBudget = 210
	f.turn(t, 1)
	f.turn(t, 1) // same height after restart
	f.height++
	f.turn(t, 2)
	f.height++
	f.turn(t, 2) // acceptance survives restart and cannot release the slot
	refusals := 0
	for _, line := range logs {
		if strings.Contains(line, "unserved declaration refused") {
			refusals++
		}
	}
	if refusals != 1 {
		t.Fatalf("logged %d refusals, want one", refusals)
	}

	var observation *workloadobs.Job
	put := w.put
	w.put = func(ctx context.Context, job *workloadobs.Job) error {
		if job.JobID == id {
			observation = job
		}
		return put(ctx, job)
	}
	f.refunded, f.included = true, true
	for range 2 {
		if _, err := restartDriver(w).step(ctx); err != nil {
			t.Fatal(err)
		}
	}
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.Spent != 2 || s.DaySpent != 2 || s.Use["m"].Reserved != 106 || s.Pending == id || g.calls.Load() != 2 || f.declarations != 2 {
		t.Fatalf("refund or gas counted incorrectly: %+v", s)
	}
	if observation == nil || observation.Cost == nil || *observation.Cost != 2 ||
		observation.Stages["refund_observed"].Height != f.height || observation.Stages["settle"].Height != 0 {
		t.Fatalf("expected a refund and two gas debits, got %+v", observation)
	}
	// Restore the original slot as a separate checkpoint to check a successful commit at the boundary.
	f.refunded, f.included = false, false
	f.commit = true
	s = state{Version: 4, Day: "2026-12-01", Address: testAddress, Use: map[string]usage{"m": {Turns: 1, Reserved: 104}}, Questions: 1,
		jobSlot: jobSlot{Pending: id, Reservation: 104, Journal: s.Journal, Active: s.Active}}
	s.Active.JobID = id
	s.Active.Time = time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}
	if sent, err := w.step(ctx); sent || err != nil {
		t.Fatal("released a committed job", sent, err)
	}
}

// With the chain's early expiry off, a job without a primary commit must leave its worker.
func TestUnservedJobLeavesWorkerWithoutEarlyExpiry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*unservedWorkerFixture)
		leave bool
	}{
		{"no_commit", func(*unservedWorkerFixture) {}, true},
		{"second_seat_only", func(f *unservedWorkerFixture) {
			f.commit, f.committer = true, "secondary"
		}, true},
		{"answered_without_commit", func(f *unservedWorkerFixture) {
			f.edit(t, func(j *workloadobs.Job) {
				j.GatewayReceipt, j.HTTPStatus, j.Error = true, 200, workloadbudget.WaitingForPrimary
				j.OpenUntil, j.DebitUntil = 41, 45
			})
		}, true},
		{"answered_inside_debit_window", func(f *unservedWorkerFixture) {
			f.edit(t, func(j *workloadobs.Job) {
				j.GatewayReceipt, j.HTTPStatus, j.Error = true, 200, workloadbudget.WaitingForPrimary
				j.OpenUntil, j.DebitUntil = 41, f.height
			})
		}, false},
		{"inside_grace_period", func(f *unservedWorkerFixture) { f.height = 159 }, false},
		{"committed", func(f *unservedWorkerFixture) { f.commit = true }, false},
		{"store_unavailable", func(f *unservedWorkerFixture) { f.unreadable = true }, false},
		{"unreadable_parameter", func(f *unservedWorkerFixture) { f.early = "unreadable" }, false},
		{"early_expiry_on", func(f *unservedWorkerFixture) { f.early = "500" }, false},
		{"early_expiry_above_height_range", func(f *unservedWorkerFixture) {
			f.early, f.height, f.w.cfg.unservedBlocks = "18446744073709551615", 280, 1
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupUnservedWorker(t)
			f.height = 160
			tc.setup(f)
			if !tc.leave {
				f.turn(t, 0)
				return
			}
			if _, err := restartDriver(f.w).step(t.Context()); err != nil {
				t.Fatal(err)
			}
			s, err := loadState(f.path)
			if err != nil || s.Pending == f.id || s.Detached[f.id] == nil || f.declarations != 0 {
				t.Fatalf("the unserved job still holds its worker: pending=%q detached=%t declarations=%d error=%v", s.Pending, s.Detached[f.id] != nil, f.declarations, err)
			}
			if s.Detached[f.id].Stages["unserved_observed"].Height != f.height || s.Spent != 101 {
				t.Fatalf("the escrow left the account: %+v", s)
			}
			// The ordinary expiry refunds the escrow long after the job left.
			f.refunded, f.height = true, 100100
			if _, err := restartDriver(f.w).step(t.Context()); err != nil {
				t.Fatal(err)
			}
			if s, err = loadState(f.path); err != nil || s.Detached[f.id] != nil || s.Spent != 1 {
				t.Fatalf("the refund was not credited: %+v %v", s, err)
			}
		})
	}
}

func (f *unservedWorkerFixture) edit(t *testing.T, change func(*workloadobs.Job)) {
	t.Helper()
	s, err := loadState(f.path)
	if err != nil {
		t.Fatal(err)
	}
	change(s.Active)
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
}

func TestDeclarationGasHeldAcrossWorkers(t *testing.T) {
	var w workload
	w.cfg.total, w.cfg.dayBudget = 1000, 1000
	const gas = 10
	const settlementGas = gas * workloadbudget.PricedSettlements
	s := state{
		debitHead: 50,
		openFees:  map[string]int64{"job": 100},
		Slots: map[int]jobSlot{1: {
			Pending: "job", Active: &workloadobs.Job{JobID: "job", Fee: 100},
			Reservation: 100 + gas + settlementGas, DeclarationGas: gas,
			Declaration: &workloadbudget.DeclarationAttempt{Height: 49, Attempts: 1, Final: true},
		}},
	}
	const balance = 1000
	const exactFit = balance - settlementGas - gas
	if why := w.fundsAvailable(&s, balance, exactFit+1); why == "" {
		t.Fatal("admission ignored declaration gas in flight on another worker")
	}
	if why := w.fundsAvailable(&s, balance, exactFit); why != "" {
		t.Fatalf("refused an admission that fits with the declaration gas held: %s", why)
	}
	s.debitHead = 50 + workloadbudget.DeclarationWindow
	if why := w.fundsAvailable(&s, balance, balance-settlementGas); why != "" {
		t.Fatalf("held declaration gas after its signing window: %s", why)
	}
}

func TestRefundWaitsForDeclarationSigningWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"accepted", http.StatusOK}, {"transport_error", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupUnservedWorker(t)
			f.early, f.height = "120", 162
			f.reply = func(int) int { return tc.status }
			f.turn(t, 1)

			f.refunded = true // The keeper refunded the escrow without including this declaration.
			f.height += workloadbudget.DeclarationWindow
			if sent, err := restartDriver(f.w).step(t.Context()); sent || err != nil {
				t.Fatalf("refund released the slot inside the signing window at height %d: sent=%v, error=%v", f.height, sent, err)
			}
			s, err := loadState(f.path)
			if err != nil || s.Pending != f.id || f.g.calls.Load() != 1 {
				t.Fatalf("refund released the slot inside the signing window at height %d: %+v %v", f.height, s, err)
			}

			f.height++
			if sent, err := restartDriver(f.w).step(t.Context()); !sent || err != nil {
				t.Fatalf("refund did not release the slot after the signing window: sent=%v, error=%v", sent, err)
			}
			s, err = loadState(f.path)
			if err != nil || s.Pending == f.id || s.Spent != 1 || s.DaySpent != 1 || f.g.calls.Load() != 2 || f.declarations != 1 {
				t.Fatalf("expected a replacement and only the opening gas after refund: %+v %v", s, err)
			}
		})
	}
}

func TestClientDeclarationStopsAfterThreeRequests(t *testing.T) {
	f := setupUnservedWorker(t)
	f.early, f.height = "120", 161
	f.reply = func(int) int { return http.StatusConflict }
	for turn := 1; turn <= 6; turn++ {
		f.turn(t, min(turn, 3))
		f.height++
	}
}

func TestUnservedWorkerLeavesAfterEarlyExpiryGrace(t *testing.T) {
	for _, inFlight := range []bool{false, true} {
		t.Run(fmt.Sprintf("in flight %t", inFlight), func(t *testing.T) {
			f := setupUnservedWorker(t)
			f.early, f.height = "120", 80
			for ; f.height <= 160; f.height += 40 {
				f.turn(t, 0)
			}
			f.height = 161
			f.reply = func(attempt int) int {
				if inFlight && attempt == 3 {
					return 0
				}
				return http.StatusConflict
			}
			for attempt := 1; attempt <= 2; attempt++ {
				f.turn(t, attempt)
				f.height++
			}
			if !inFlight {
				f.turn(t, 3)
			}
			f.unreadable = true
			for f.height = 200; f.height <= 240; f.height += 40 {
				f.turn(t, f.declarations)
			}
			f.unreadable = false
			f.height = 40 + 120 + f.w.cfg.unservedBlocks - 1
			f.turn(t, 3)
			f.height++
			if inFlight {
				f.turn(t, 3)
				f.height += workloadbudget.DeclarationWindow
			}
			f.included = true
			if sent, err := restartDriver(f.w).step(t.Context()); !sent || err != nil {
				t.Fatalf("height %d: worker did not leave, sent=%v, error=%v", f.height, sent, err)
			}
			s, err := loadState(f.path)
			if err != nil || s.Detached[f.id] == nil || s.Spent != 102 || s.Use["m"].Reserved != 206 || f.declarations != 3 {
				t.Fatalf("expected detachment and both gas debits at height %d: %+v %v", f.height, s, err)
			}
			if s.Pending == "" || s.SeenBlocks != 0 || s.SeenHeight != 0 {
				t.Fatalf("the next job %q starts with the age of the last one: %d blocks at %d", s.Pending, s.SeenBlocks, s.SeenHeight)
			}
			f.refunded, f.height = true, 100100
			if _, err := restartDriver(f.w).step(t.Context()); err != nil {
				t.Fatal(err)
			}
			s, err = loadState(f.path)
			if err != nil || s.Detached[f.id] != nil || s.Spent != 2 || s.Use["m"].Reserved != 106 {
				t.Fatalf("expected only the escrow to be refunded: %+v %v", s, err)
			}
		})
	}
}

// A driver back from a long stop asks for the declarations it is allowed before the job leaves its
// worker, and the worker is freed even when no declaration can succeed.
func TestUnservedJobAfterLongStop(t *testing.T) {
	unavailable := http.StatusServiceUnavailable
	for _, tc := range []struct {
		name             string
		seen             []int64 // heights of the turns before the stop
		height, step     int64
		unserved, budget int64
		reply, want      int
		turns            int64 // turns the job keeps its worker after the stop
	}{
		{"one block before leaving", nil, 279, 1, 120, 210, unavailable, 3, 200},
		{"stopped since the opening", nil, 900, 1, 120, 210, unavailable, 3, 200},
		{"stopped halfway", []int64{80, 120, 160}, 900, 1, 120, 210, unavailable, 3, 80},
		{"slow turns", nil, 900, 1000, 120, 210, unavailable, 3, 5},
		{"one unserved block", nil, 900, 1, 1, 210, unavailable, 3, 120},
		{"declaration refused", nil, 900, 1, 120, 210, http.StatusUnprocessableEntity, 1, 200},
		{"accepted without effect", nil, 900, 10, 120, 210, http.StatusAccepted, 20, 20},
		{"no budget for the gas", nil, 900, 1, 120, 101, http.StatusOK, 0, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupUnservedWorker(t)
			f.w.cfg.concurrency = 0
			f.w.cfg.dayBudget, f.w.cfg.unservedBlocks, f.w.cfg.declareBlocks = tc.budget, tc.unserved, tc.unserved
			f.early = "120"
			f.reply = func(int) int { return tc.reply }
			for _, f.height = range tc.seen {
				f.turn(t, 0)
			}
			f.height = tc.height
			puts := 0
			put := f.w.put
			f.w.put = func(ctx context.Context, job *workloadobs.Job) error {
				puts++
				return put(ctx, job)
			}
			leaveAt := tc.height + tc.turns*tc.step
			const firstTurns = workloadbudget.MaxDeclarationAttempts + workloadbudget.DeclarationWindow
			for f.height < leaveAt {
				if _, err := restartDriver(f.w).step(t.Context()); err != nil {
					t.Fatal(err)
				}
				s, err := loadState(f.path)
				if err != nil || s.Pending != f.id || s.Spent != 101 {
					t.Fatalf("height %d: the job must keep its worker: %+v %v", f.height, s, err)
				}
				if held := s.DaySpent + s.DeclarationGas; held > f.w.cfg.dayBudget {
					t.Fatalf("height %d: %d committed of a budget of %d", f.height, held, f.w.cfg.dayBudget)
				}
				f.height += tc.step
				// Only the one-block cases have a long idle stretch. Play the restart,
				// the declaration attempts and the last two turns through the driver.
				// In between, check every height in memory and persist the age once.
				if tc.step == 1 && f.height == tc.height+firstTurns {
					if f.declarations != tc.want || s.Active == nil || s.declarationInFlight(f.height) {
						t.Fatalf("height %d: expected %d declarations and an idle job, got %d: %+v", f.height, tc.want, f.declarations, s)
					}
					for f.height < leaveAt-1 {
						if (s.Declaration == nil || s.Declaration.CanTry(f.height)) && s.DaySpent+f.w.cfg.gas <= tc.budget {
							t.Fatalf("height %d: the driver could still declare the job", f.height)
						}
						f.w.seeAge(&s.jobSlot, s.Active.Stages["open"].Height, f.height)
						if f.w.unservedAt(t.Context(), s.Active, f.height, s.SeenBlocks, true) {
							t.Fatalf("height %d: the job must still hold its worker", f.height)
						}
						f.height++
					}
					if err := saveState(f.path, s); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := restartDriver(f.w).step(t.Context()); err != nil {
				t.Fatal(err)
			}
			s, err := loadState(f.path)
			if tc.step == 1 && puts > firstTurns+2 {
				t.Fatalf("got %d persisted observations, expected only the attempts, signing window and last two turns; replay idle blocks in memory", puts)
			}
			if err != nil || s.Pending == f.id || s.Detached[f.id] == nil || s.Spent != 101 || f.declarations != tc.want {
				t.Fatalf("height %d: the job must leave its worker after %d declarations, got %d: %+v %v", f.height, tc.want, f.declarations, s, err)
			}
		})
	}
}

func TestDeclarationRetriesTransientFailuresAtLaterHeights(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"service_unavailable", http.StatusServiceUnavailable},
		{"precondition_failed", http.StatusPreconditionFailed},
		{"transport_error", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupUnservedWorker(t)
			f.early, f.height = "120", 161
			f.reply = func(int) int { return tc.status }
			for attempt := 1; attempt <= 3; attempt++ {
				f.turn(t, attempt)
				s := f.turn(t, attempt) // Restarting at the same height cannot retry.
				if tc.status == 0 {
					if s.DeclarationGas != 1 {
						t.Fatalf("lost declaration gas hold after transport failure: %+v", s)
					}
					for range workloadbudget.DeclarationWindow {
						f.height++
						f.turn(t, attempt)
					}
				}
				f.height++
			}
			for range workloadbudget.DeclarationWindow + 1 {
				f.turn(t, 3)
				f.height++
			}
		})
	}
}

func TestClientDeclarationKeepsAffirmativeChainRefusalFinal(t *testing.T) {
	f := setupUnservedWorker(t)
	f.early, f.height = "120", 161
	f.reply = func(int) int { return http.StatusUnprocessableEntity }
	for range workloadbudget.DeclarationWindow + 2 {
		s := f.turn(t, 1)
		if s.Declaration == nil || !s.Declaration.Final {
			t.Fatalf("chain refusal did not remain final: %+v", s.Declaration)
		}
		f.height++
	}
}

func TestCertifiedRefusalReleasesQuota(t *testing.T) {
	for _, flag := range []string{"not_broadcast", "no_debit"} {
		w, _, dir := stepSetup(t, "10000", fmt.Sprintf(`{"workload":{"opening_refused":true,"%s":true}}`, flag), 409)
		if _, err := w.step(context.Background()); err != nil {
			t.Fatal(err)
		}
		s, err := loadState(filepath.Join(dir, "state.json"))
		if err != nil || s.Pending != "" || s.Questions != 0 || s.Use["m"].Turns != 0 || s.Use["m"].Reserved != 0 {
			t.Errorf("%s consumed a question, turn or reservation: %+v %v", flag, s, err)
		}
	}
}

func TestUnservedBlockBounds(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  int64
	}{{"", 120}, {"1", 1}, {"100000", 100000}, {"0", 0}, {"100001", 0}, {"abc", 0}} {
		env := goodEnv(t)
		env["DENDRA_WORKLOAD_UNSERVED_BLOCKS"] = tc.value
		cfg, err := loadConfig(envOf(env))
		if (err == nil) != (tc.want > 0) || cfg.unservedBlocks != tc.want {
			t.Errorf("%q: got %d, %v", tc.value, cfg.unservedBlocks, err)
		}
	}
}

func TestRefusalAtUTCBoundaryReleasesOriginalReservation(t *testing.T) {
	w, _, dir := stepSetup(t, "10000", `{"workload":{"opening_refused":true,"not_broadcast":true}}`, 409)
	path := filepath.Join(dir, "state.json")
	midnight := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	w.now = func() time.Time {
		s, err := loadState(path)
		if err == nil && s.Pending != "" {
			return midnight
		}
		return midnight.Add(-time.Millisecond)
	}
	if _, err := w.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, err := loadState(path)
	if err != nil || s.Pending != "" || s.Questions != 0 || s.Use["m"].Reserved != 0 {
		t.Fatal("UTC rollover stranded the original allowance", s.Use, err)
	}
}

func TestReceiptCleanupDoesNotOccupyWorker(t *testing.T) {
	w, g, _ := stepSetup(t, "10000", `{"workload":{"opening_refused":true,"not_broadcast":true}}`, 409)
	w.cfg.concurrency = 2 // The presence fixture admits only one concurrent job.
	at := w.now()
	w.now = func() time.Time { return at }
	for slot := range 2 {
		if _, err := w.stepLocked(context.Background(), slot); err != nil {
			t.Fatal(err)
		}
		at = at.Add(refusalCooldown)
	}
	if g.calls.Load() != 2 {
		t.Fatal("receipt cleanup occupied the freed worker", g.calls.Load())
	}
}
