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
	w                  *workload
	g                  *gateway
	path, id           string
	height             int64
	early              string
	refunded, included bool
	commit, unreadable bool
	declarations       int
	reply              func(int) int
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
			fmt.Fprint(out, `{"members":["miner"]}`)
		case strings.HasSuffix(r.URL.Path, "/declare"):
			if r.Header.Get("X-Dendra-Gas") != "1" || r.Header.Get("X-Dendra-Height") != fmt.Sprint(f.height) {
				t.Fatal("declaration lacks the bounded authorization", r.Header)
			}
			checkpoint, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(checkpoint), `"declaration"`) {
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
			if f.included {
				sequence++
			}
			fmt.Fprintf(out, `{"info":{"address":%q,"sequence":"%d","pub_key":%s}}`, testAddress, sequence, keyJSON)
		case strings.HasSuffix(r.URL.Path, "/txs") && strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent"):
			opening := fmt.Sprintf(`{"txhash":"%064X","height":"40","timestamp":"2026-12-01T11:00:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"101udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"0"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":%q,"job_id":%q,"fee":"100"}]}}}`, 1, testAddress, keyJSON, testAddress, id)
			if f.included {
				declaration := fmt.Sprintf(`{"txhash":"%064X","height":"163","timestamp":"2026-12-01T11:30:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"1udndr"}]}],"tx":{"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"1"}]},"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgDeclareUnserved","creator":%q,"job_id":%q}]}}}`, 2, testAddress, keyJSON, testAddress, id)
				fmt.Fprintf(out, `{"total":"2","tx_responses":[%s,%s]}`, opening, declaration)
			} else {
				fmt.Fprintf(out, `{"total":"1","tx_responses":[%s]}`, opening)
			}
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
				fmt.Fprintf(out, `{"pagination":{},"commit":[{"job_id":%q}]}`, id+"__miner")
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
	for slot := range 2 {
		if _, err := w.stepLocked(context.Background(), slot); err != nil {
			t.Fatal(err)
		}
	}
	if g.calls.Load() != 2 {
		t.Fatal("receipt cleanup occupied the freed worker", g.calls.Load())
	}
}
