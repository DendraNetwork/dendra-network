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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func TestDetachedDeclarations(t *testing.T) {
	for _, later := range []bool{false, true} {
		t.Run(fmt.Sprintf("later_day_%t", later), func(t *testing.T) {
			f := newDeclarationTrial(t, later)
			f.check(t)
		})
	}
}

type declarationTrial struct {
	w, driver                                 *workload
	gateway                                   *gateway
	path, early, committed, refused, accepted string
	now                                       time.Time
	later, refunded                           bool
	head                                      int64
	jobReads, anchors                         int
	missingAnchors                            map[string]bool
	asked                                     []string
	observation                               *workloadobs.Job
	rows                                      []json.RawMessage
	initial                                   state
	base                                      http.RoundTripper
}

const (
	declarationJobs    = 500
	declarationFee     = 100
	declarationOpenGas = 1
	declarationGas     = 5
	declarationJournal = "0123456789abcdef0123456789abcdef"
)

func declarationJob(i int) string { return fmt.Sprintf("w%032x", (i+3)%declarationJobs) }

func newDeclarationTrial(t *testing.T, later bool) *declarationTrial {
	t.Helper()
	w, g, dir := stepSetup(t, "1000000", `{"status":"waiting for primary answer"}`, http.StatusAccepted)
	w.cfg.gas, w.cfg.jobMax = declarationGas, declarationFee+declarationGas*(1+workloadbudget.PricedSettlements)
	w.cfg.total, w.cfg.dayBudget, w.cfg.concurrency = 1000000, 1000000, 0
	w.cfg.declareBlocks = 120
	path := dir + "/state.json"

	f := &declarationTrial{w: w, gateway: g, path: path, now: w.now(), head: 1000, early: "0", later: later, missingAnchors: map[string]bool{}, base: w.http.Transport}
	w.now = func() time.Time { return f.now }
	at := f.now
	s := state{Version: 5, Address: testAddress, Day: at.Format(time.DateOnly),
		Detached: map[string]*workloadobs.Job{}, Use: map[string]usage{"m": {Reserved: declarationJobs * (declarationFee + declarationOpenGas)}}}

	f.committed, f.refused, f.accepted = declarationJob(declarationJobs-1), declarationJob(declarationJobs-2), declarationJob(declarationJobs-3)
	for i := range declarationJobs {
		id, height := declarationJob(declarationJobs-1-i), int64(40+i)
		f.addDebit(t, id, "/dendra.jobs.v1.MsgOpenJob", height, declarationFee+declarationOpenGas, 0)
		s.Detached[id] = &workloadobs.Job{JobID: id, Fee: declarationFee, Model: "m", Journal: declarationJournal, Time: at,
			Stages: map[string]workloadobs.Stage{"open": {Height: height}, "unserved_observed": {Height: height + 120}},
			Debits: []workloadobs.Debit{{Amount: declarationFee + declarationOpenGas}},
		}
	}
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}

	f.initial = s
	w.put = func(_ context.Context, j *workloadobs.Job) error {
		if j.JobID == f.accepted {
			f.observation = j
		}
		return nil
	}
	w.cfg.rpc = w.cfg.rest

	w.http = workloadHTTP(roundTrip(func(r *http.Request) (*http.Response, error) { return f.respond(t, r) }))
	return f
}

func (f *declarationTrial) addDebit(t *testing.T, id, msg string, height, amount int64, code int) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"txhash": fmt.Sprintf("%064X", len(f.rows)+1), "height": strconv.FormatInt(height, 10), "timestamp": f.now, "code": code,
		"events": []any{map[string]any{"type": "coin_spent", "attributes": []map[string]string{
			{"key": "spender", "value": testAddress}, {"key": "amount", "value": fmt.Sprintf("%dudndr", amount)},
		}}},
		"tx": map[string]any{
			"auth_info": map[string]any{"signer_infos": []any{map[string]any{"public_key": fixtureKey, "sequence": strconv.Itoa(len(f.rows))}}},
			"body":      map[string]any{"messages": []any{map[string]any{"@type": msg, "creator": testAddress, "job_id": id, "fee": "100"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.rows = append(f.rows, raw)
}

func (f *declarationTrial) respond(t *testing.T, r *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
	id := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	switch {
	case id == "params":
		fmt.Fprintf(out, `{"params":{"job_early_expiry_blocks":%q}}`, f.early)
	case id == "latest":
		fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":%q}}}`, f.head, f.now.Format(time.RFC3339))
	case strings.Contains(r.URL.Path, "/account_info/"):
		json.NewEncoder(out).Encode(map[string]any{"info": map[string]any{"address": testAddress, "sequence": strconv.Itoa(len(f.rows)), "pub_key": fixtureKey}})
	case id == "txs" && strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent"):
		first, last := searchedBlocks(t, r)
		found := []json.RawMessage{}
		for _, raw := range f.rows {
			var row struct{ Height json.Number }
			if err := json.Unmarshal(raw, &row); err != nil {
				t.Fatal(err)
			}
			if height, _ := row.Height.Int64(); height >= first && height <= last {
				found = append(found, raw)
			}
		}
		json.NewEncoder(out).Encode(map[string]any{"total": strconv.Itoa(len(found)), "tx_responses": found[:min(100, len(found))]})
	case strings.Contains(r.URL.Path, "/job/"):
		f.jobReads++
		status := "open"
		if id == f.accepted && f.refunded {
			status += "+expired+refunded"
		}
		fmt.Fprintf(out, `{"job":{"job_id":%q,"client":%q,"fee":"100","state":%q}}`, id, testAddress, status)
	case id == "abci_query":
		f.anchors++
		key, _ := hex.DecodeString(strings.TrimPrefix(r.URL.Query().Get("data"), "0x"))
		job := strings.TrimPrefix(string(key), "job_answer_anchor/value/")
		if f.missingAnchors[job] {
			fmt.Fprint(out, `{"result":{"response":{}}}`)
			break
		}
		var value [8]byte
		binary.BigEndian.PutUint64(value[:], uint64(f.initial.Detached[job].Stages["open"].Height-1))
		fmt.Fprintf(out, `{"result":{"response":{"height":"%d","key":%q,"value":%q}}}`, f.head, base64.StdEncoding.EncodeToString(key), base64.StdEncoding.EncodeToString(value[:]))
	case strings.Contains(r.URL.Path, "/assigned_committee/"):
		fmt.Fprint(out, `{"members":["primary","other"]}`)
	case id == "commit":
		key, _ := base64.StdEncoding.DecodeString(r.URL.Query().Get("pagination.key"))
		if string(key) == f.committed+"__other" {
			fmt.Fprintf(out, `{"pagination":{},"commit":[{"job_id":%q}]}`, key)
		} else {
			fmt.Fprint(out, `{"pagination":{},"commit":[]}`)
		}
	case id == "declare":
		if r.Header.Get("X-Dendra-Gas") != strconv.Itoa(declarationGas) || r.Header.Get("X-Dendra-Height") != strconv.FormatInt(f.head, 10) || r.Header.Get("X-Dendra-Journal") != declarationJournal {
			t.Fatal("detached declaration lacks a bounded authorization", r.Header)
		}
		id := r.Header.Get("X-Dendra-Job")
		if !f.driver.mu.TryLock() {
			t.Error("the gateway is blocking other workers from admission")
		} else {
			f.driver.mu.Unlock()
		}
		before, err := loadState(f.path)
		if err != nil || before.DetachedGas != declarationGas || before.DetachedDeclarations[id].Height != f.head {
			t.Error("the declaration was sent before holding its gas durably", err)
		}
		before.debitHead = f.head
		if f.w.fundsAvailable(&before, 2000000, f.w.cfg.dayBudget-before.DaySpent) == "" {
			t.Error("an opening could spend the held declaration gas")
		}
		f.asked = append(f.asked, id)
		if id == f.refused {
			out.WriteHeader(http.StatusUnprocessableEntity)
		} else if f.later && id == f.accepted {
			return nil, errors.New("declaration response lost")
		} else {
			out.WriteHeader(http.StatusOK)
		}
	default:
		return f.base.RoundTrip(r)
	}
	return out.Result(), nil
}

func (f *declarationTrial) turn(t *testing.T, sent bool, want ...string) state {
	t.Helper()
	f.jobReads, f.anchors = 0, 0
	f.driver = restartDriver(f.w)
	if got, err := f.driver.step(t.Context()); err != nil || sent != got || !slices.Equal(f.asked, want) {
		t.Fatalf("height %d: sent = %t, declarations = %v, want %t and %v, error = %v", f.head, got, f.asked, sent, want, err)
	}
	if f.jobReads > 16 || f.anchors > 8 {
		t.Fatalf("height %d read %d jobs and %d anchors in one turn", f.head, f.jobReads, f.anchors)
	}
	s, err := loadState(f.path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (f *declarationTrial) check(t *testing.T) {
	t.Helper()
	at := f.now
	f.turn(t, false)
	f.early = "unreadable"
	f.turn(t, false)
	f.early = "80"
	f.w.cfg.concurrency = 1
	f.turn(t, true)
	if f.gateway.calls.Load() != 1 {
		t.Fatal("the opening must go first")
	}
	f.w.cfg.dayBudget = declarationJobs * (declarationFee + declarationOpenGas)
	f.turn(t, false)
	f.w.cfg.dayBudget = 1000000
	f.w.cfg.total = declarationJobs * (declarationFee + declarationOpenGas)
	f.turn(t, false)
	f.w.cfg.total = 1000000
	f.turn(t, false, f.refused)
	f.addDebit(t, f.refused, workloadbudget.DeclareUnserved, f.head+1, 3, 5)
	f.head += workloadbudget.DeclarationWindow
	f.turn(t, false, f.refused)
	f.head++
	if f.later {
		f.now = at.AddDate(0, 0, 1)
	}
	f.turn(t, false, f.refused, f.accepted)
	f.addDebit(t, f.accepted, workloadbudget.DeclareUnserved, f.head+1, 2, 0)
	f.head++
	f.turn(t, false, f.refused, f.accepted)
	f.refunded, f.early = true, "0"
	f.head += 20
	wantDay := int64(declarationJobs*(declarationFee+declarationOpenGas) + 3 + 2 - declarationFee)
	if f.later {
		wantDay = 2
	}
	for range 2 {
		got := f.turn(t, false, f.refused, f.accepted)
		if got.Spent != declarationJobs*(declarationFee+declarationOpenGas)+3+2-declarationFee || got.DaySpent != wantDay || got.Gross != declarationJobs*(declarationFee+declarationOpenGas)+3+2 ||
			len(got.Refunds) != 1 || got.Detached[f.accepted] != nil || got.Detached[f.refused] == nil || got.Detached[f.committed] == nil {
			t.Fatalf("incorrect refund or outstanding escrow: spent = %d, day = %d, gross = %d, refunds = %v, detached = %d", got.Spent, got.DaySpent, got.Gross, got.Refunds, len(got.Detached))
		}
		if f.observation == nil || f.observation.Cost == nil || *f.observation.Cost != declarationOpenGas+2 || len(f.observation.Debits) != 2 {
			t.Fatalf("refund observation is missing the declaration fee: %+v", f.observation)
		}
	}
	f.early = "80"
	for i := declarationJobs - 4; i > declarationJobs-12; i-- {
		f.missingAnchors[declarationJob(i)] = true
	}
	f.head++
	f.turn(t, false, f.refused, f.accepted)
	f.head++
	f.turn(t, false, f.refused, f.accepted, declarationJob(declarationJobs-12))
}

// The chain allows the declaration from block 121 (anchor 40, early expiry 80), but a miner may still be
// working: the driver leaves it the time a job may keep its worker (opening at 40, 120 blocks).
func TestSlowMinerKeepsItsJobUntilTheWorkerGivesUp(t *testing.T) {
	f := setupUnservedWorker(t)
	f.early = "80"
	f.reply = func(int) int { return http.StatusServiceUnavailable }
	for _, height := range []int64{121, 130, 159, 160} {
		f.height = height
		f.turn(t, 0)
	}
	f.height = 161
	f.turn(t, 1)
}

func TestDetachedJournalWaitsForClosure(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	base := f.w.http.Transport
	var acks int
	var replaceJournal bool
	f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if replaceJournal && strings.HasSuffix(r.URL.Path, "/identity") {
			out := httptest.NewRecorder()
			fmt.Fprint(out, `{"generation":"ffffffffffffffffffffffffffffffff"}`)
			return out.Result(), nil
		}
		if strings.HasSuffix(r.URL.Path, "/ack") {
			acks++
			return httptest.NewRecorder().Result(), nil
		}
		return base.RoundTrip(r)
	})
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || acks != 0 {
		t.Fatalf("detachment acknowledged the live journal: acks=%d, error=%v", acks, err)
	}
	f.refunded, f.height, replaceJournal = true, 100100, true
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || acks != 0 {
		t.Fatalf("cleanup reached a replacement journal: acks=%d, error=%v", acks, err)
	}
	replaceJournal = false
	for range 2 {
		if _, err := restartDriver(f.w).step(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if acks != 1 {
		t.Fatalf("refund must acknowledge exactly once, got %d", acks)
	}
}

func TestOldDetachedJobWaitsForDeclarationAge(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.early = "80"
	f.reply = func(int) int { return http.StatusAccepted }
	f.w.cfg.declareBlocks = 4320
	base := f.w.http.Transport
	anchorReads := 0
	f.w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/abci_query" {
			anchorReads++
		}
		return base.RoundTrip(r)
	})
	f.height = 4359
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != 0 || anchorReads != 0 {
		t.Fatalf("looked up the answer anchor before the opening was old enough: reads=%d, declarations=%d, error=%v", anchorReads, f.declarations, err)
	}
	f.height++
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != 0 {
		t.Fatalf("declared an old detached job too early: calls=%d, error=%v", f.declarations, err)
	}
	f.height++
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != 1 {
		t.Fatalf("job did not become eligible: calls=%d, error=%v", f.declarations, err)
	}
}

func TestDetachedDeclarationReloadsAndRespectsOtherWindows(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	f.w.cfg.declareBlocks = 4320
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.early, f.height = "80", 4364
	s, err := loadState(f.path)
	if err != nil {
		t.Fatal(err)
	}
	j := s.Detached[f.id]
	j.DebitUntil = f.height - 1
	attempt := (workloadbudget.DeclarationAttempt{}).Start(f.height)
	other := *j
	other.JobID = "wbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	s.Slots[1] = jobSlot{Active: &other, Pending: other.JobID, Reservation: other.Fee, Declaration: &attempt, DeclarationGas: 1}
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
	f.reply = func(int) int {
		latest, err := loadState(f.path)
		if err != nil {
			t.Fatal(err)
		}
		latest.creditPayment(latest.Day, "concurrent")
		if err := saveState(f.path, latest); err != nil {
			t.Fatal(err)
		}
		return http.StatusAccepted
	}
	turn := func(want int) state {
		t.Helper()
		if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != want {
			t.Fatalf("height %d: declarations=%d, want %d, error=%v", f.height, f.declarations, want, err)
		}
		s, err := loadState(f.path)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s = turn(0)
	delete(s.Slots, 1)
	s.Detached[f.id].DebitUntil = f.height
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
	turn(0)
	s.Detached[f.id].DebitUntil = f.height - 1
	s.Late = map[string]lateAttempt{f.id: {Attempts: 1, Gas: 1, Until: f.height, Next: f.height + 2}}
	if err := saveState(f.path, s); err != nil {
		t.Fatal(err)
	}
	turn(0)
	f.height++
	s = turn(1)
	if s.Paid["concurrent"] != 1 || s.DetachedDeclarations[f.id].Attempts != 0 || s.DetachedGas != 0 {
		t.Fatalf("lost the concurrent checkpoint or kept a deferred attempt: %+v", s)
	}
}

func TestDetachedDeclarationSkipsClosedJob(t *testing.T) {
	f := setupUnservedWorker(t)
	f.w.cfg.concurrency = 0
	f.w.cfg.declareBlocks = 4320
	f.height = 160
	if _, err := restartDriver(f.w).step(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.early, f.height, f.jobState = "80", 4364, "open+finalized"
	f.reply = func(int) int { return http.StatusAccepted }
	if _, err := restartDriver(f.w).step(t.Context()); err != nil || f.declarations != 0 {
		t.Fatalf("declared a non-open job: calls=%d, error=%v", f.declarations, err)
	}
}
