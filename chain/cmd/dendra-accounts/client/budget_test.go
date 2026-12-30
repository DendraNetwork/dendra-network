package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type brokenBody struct{ io.Reader }

func (b brokenBody) Read(p []byte) (int, error) {
	n, _ := b.Reader.Read(p)
	return n, io.ErrUnexpectedEOF
}

func TestIncompleteBalance(t *testing.T) {
	for _, amount := range []string{"30000000", "+030000000"} {
		w := workload{cfg: config{rest: "http://node"}, http: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			var b io.Reader = strings.NewReader(fmt.Sprintf(`{"balance":{"denom":"udndr","amount":%q}}`, amount))
			if amount == "30000000" {
				b = brokenBody{b}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(b)}, nil
		})}}
		if _, err := w.readBalance(context.Background()); err == nil {
			t.Errorf("accepted balance %s", amount)
		}
	}
}

func TestStateRequired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	for _, s := range []string{"missing", "", "{}", "null", `{"day":"2026-12-01"}`} {
		if s != "missing" {
			if err := os.WriteFile(path, []byte(s), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := loadState(path); err == nil {
			t.Errorf("accepted state %q", s)
		}
	}
}

var fixtureKey = map[string]string{"@type": "/cosmos.crypto.secp256k1.PubKey", "key": "AgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}

// Each row describes the committed debits of the same key. Incoming transfers do not change them.
type admissionCase struct {
	name, day     string
	closed, today int64
	bal           int64
	locked        bool
}

func TestBudgetAdmission(t *testing.T) {
	at := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	const lastDebit = 4000

	cases := []admissionCase{
		{"remaining_day", "2026-12-02", 0, 4999999, 25000001, false},
		{"remaining_total", "2026-12-02", 29999999, 0, 30000000, false},
		{"gas_day", "2026-12-02", 0, 4898001, 25000000, false},
		{"gas_total", "2026-12-02", 29898001, 0, 30000000, false},
		{"funding_after_debit", "2026-12-02", 0, 4999999, 28000000, false},
		{"last_debit_at_midnight", "2026-12-01", 29899000, 0, 30000000, false},
		{"offset_into_today", "2026-12-02", 0, 5000000, 25000000, false},
		{"offset_into_yesterday", "2026-12-02", 0, 5000000, 25000000, false},
		{"clock_rollback", "2026-12-03", 0, 0, 30000000, false},
		{"concurrent_driver", "2026-12-02", 0, 0, 30000000, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := goodEnv(t)
			cfg, err := loadConfig(envOf(env))
			if err != nil {
				t.Fatal(err)
			}
			w := newWorkload(t, cfg, &at)
			installTestApproval(t, w)
			stateDay := at.Format("2006-01-02")
			s := map[string]any{"version": 2, "address": testAddress, "day": c.day, "spent_udndr": 0, "day_spent_udndr": 0, "pending": "", "questions": 0, "next": 0, "day_start_udndr": 30000000, "day_carried_udndr": 0, "last_udndr": 30000000}
			if c.name == "last_debit_at_midnight" {
				s["spent_udndr"] = c.closed - lastDebit
			}
			raw, _ := json.Marshal(s)
			path := filepath.Join(cfg.dataDir, "state.json")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if c.locked {
				d, err := os.Open(cfg.dataDir)
				if err != nil {
					t.Fatal(err)
				}
				defer d.Close()
				if err := syscall.Flock(int(d.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
			}
			receipts := c.debits(stateDay, lastDebit)
			posts := 0
			w.put = func(context.Context, *workloadobs.Job) error { return nil }
			w.http = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				if out := modelFixture(r, w.cfg.fee); out != nil {
					return out, nil
				}
				var doc any
				switch {
				case strings.HasSuffix(r.URL.Path, "/identity"):
					doc = map[string]string{"generation": "0123456789abcdef0123456789abcdef"}
				case r.Method == "POST":
					posts++
					doc = map[string]string{"error": "unexpected request"}
				case strings.Contains(r.URL.Path, "/balances/"):
					doc = map[string]any{"balance": map[string]string{"denom": "udndr", "amount": fmt.Sprint(c.bal)}}
				case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
					doc = map[string]any{"block": map[string]any{"header": map[string]any{"height": "41", "time": at}}}
				case strings.Contains(r.URL.Path, "/account_info/"):
					doc = map[string]any{"info": map[string]any{"address": testAddress, "sequence": fmt.Sprint(len(receipts)), "pub_key": fixtureKey}}
				case strings.HasSuffix(r.URL.Path, "/txs"):
					raw, _ := json.Marshal(map[string]any{"total": fmt.Sprint(len(receipts)), "tx_responses": receipts})
					doc = json.RawMessage(searched(t, r, string(raw)))
				default:
					t.Fatalf("unexpected request %s", r.URL)
				}
				raw, _ := json.Marshal(doc)
				return &http.Response{StatusCode: 200, Header: r.Header.Clone(), Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})}
			sent, err := w.step(context.Background())
			if c.name == "offset_into_yesterday" {
				if posts != 1 || !sent || err != nil {
					t.Fatalf("previous UTC day blocked dispatch: %v", err)
				}
				return
			}
			if posts != 0 || sent {
				t.Fatal("admitted a paid request")
			}
			if err != nil && !c.locked && c.name != "clock_rollback" {
				t.Fatalf("invalid fixture: %v", err)
			}
			if c.name == "last_debit_at_midnight" {
				checkpoint, err := loadState(path)
				if err != nil || checkpoint.Day != stateDay || checkpoint.Spent != c.closed || checkpoint.DaySpent != 0 {
					t.Fatalf("incorrect debit totals after midnight: day=%s lifetime=%d today=%d error=%v", checkpoint.Day, checkpoint.Spent, checkpoint.DaySpent, err)
				}
			}
		})
	}
}

func (c admissionCase) debits(stateDay string, lastDebit int64) []any {
	receipts := []any{}
	amounts := []int64{c.closed, c.today}
	times := []string{"2026-12-01T10:00:00Z", stateDay + "T00:01:00Z"}
	if c.name == "last_debit_at_midnight" {
		amounts = []int64{c.closed - lastDebit, lastDebit}
		times[1] = "2026-12-01T23:59:59Z"
	}
	if c.name == "offset_into_today" {
		times[1] = "2026-12-01T22:30:00-02:00"
	}
	if c.name == "offset_into_yesterday" {
		times[1] = "2026-12-02T00:30:00+02:00"
	}
	for i, amt := range amounts {
		if amt == 0 {
			continue
		}
		receipts = append(receipts, map[string]any{"height": "40", "tx": map[string]any{"auth_info": map[string]any{"signer_infos": []any{map[string]any{"public_key": fixtureKey, "sequence": fmt.Sprint(len(receipts))}}}}, "txhash": fmt.Sprintf("%064X", i+1), "timestamp": times[i], "events": []any{map[string]any{"type": "coin_spent", "attributes": []any{map[string]string{"key": "spender", "value": testAddress}, map[string]string{"key": "amount", "value": fmt.Sprint(amt) + "udndr"}}}}})
	}

	return receipts
}

func TestCheckpointWaitsForIndexedSettlement(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	ctx := context.Background()
	w.cfg.gas, w.cfg.jobMax = 3, 112
	var finalized *workloadobs.Job
	w.put = func(ctx context.Context, job *workloadobs.Job) error {
		if job.Cost != nil {
			finalized = job
		}
		return nil
	}
	if sent, err := w.step(ctx); !sent || err != nil {
		t.Fatal(sent, err)
	}
	if sent, err := w.step(ctx); sent || err != nil || g.calls.Load() != 1 {
		t.Fatal("unindexed job was repeated", err)
	}
	checkpoint, err := loadState(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(checkpoint.Paid) != 0 {
		t.Fatal("a gateway answer without an indexed settlement was counted as paid", checkpoint.Paid)
	}
	foreign := true
	fixture := mockSettlement(t, w, checkpoint.Pending, &foreign, 100)
	if sent, err := w.step(ctx); sent || err == nil {
		t.Fatal("foreign receipt concealed a missing debit")
	}
	foreign = false
	fixture.missingOpen = true
	if sent, err := w.step(ctx); sent || err == nil || g.calls.Load() != 1 {
		t.Fatal("released a settlement without its opening")
	}
	fixture.missingOpen, fixture.settlementHeight = false, ""
	if sent, err := w.step(ctx); sent || err == nil || g.calls.Load() != 1 {
		t.Fatal("released a settlement without an inclusion height")
	}
	fixture.settlementHeight = "42"
	if sent, err := w.step(ctx); sent || err == nil || g.calls.Load() != 1 {
		t.Fatal("released a settlement outside the verified head")
	}
	fixture.settlementHeight = "41"
	if sent, err := w.step(ctx); !sent || err != nil || g.calls.Load() != 2 {
		t.Fatal("settled job did not release its reservation", err)
	}
	s, err := loadState(filepath.Join(dir, "state.json"))
	if err != nil || s.Spent != 105 || s.DaySpent != 105 {
		t.Fatal("bank debits lost after credit", s, err)
	}
	if s.PaidDay != s.Day || s.Paid["text-8gb"] != 1 {
		t.Fatal("the indexed settlement missed the class's paid count", s.PaidDay, s.Paid)
	}
	if finalized == nil || *finalized.Cost != 105 || finalized.Escrow == nil || *finalized.Escrow != 100 || len(finalized.Debits) != 2 || finalized.Stages["open"].Height != 40 || finalized.Stages["settle"].Height != 41 {
		t.Fatal("final observation did not retain both actual debits", finalized)
	}
}

func TestRestartKeepsAnIndexedPaymentOnItsSettlementDay(t *testing.T) {
	w, _, dir := stepSetup(t, "10000", goodAnswer, 200)
	ctx := context.Background()
	if sent, err := w.step(ctx); !sent || err != nil {
		t.Fatal(sent, err)
	}
	path := filepath.Join(dir, "state.json")
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	foreign := false
	mockSettlement(t, w, s.Pending, &foreign, 100)
	at := w.now().Add(24 * time.Hour)
	w.now = func() time.Time { return at }
	base := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/blocks/latest") {
			out := httptest.NewRecorder()
			fmt.Fprintf(out, `{"block":{"header":{"height":"42","time":%q}}}`, at.Format(time.RFC3339))
			return out.Result(), nil
		}
		return base.RoundTrip(r)
	})
	if _, err := restartDriver(w).step(ctx); err != nil {
		t.Fatal(err)
	}
	s, err = loadState(path)
	if err != nil || s.Spent != 105 || s.PaidDay != at.Format(time.DateOnly) || len(s.Paid) != 0 {
		t.Fatalf("yesterday's indexed settlement changed today's paid count: day=%s paid=%v spent=%d err=%v", s.PaidDay, s.Paid, s.Spent, err)
	}
}

func TestExplicitInitialization(t *testing.T) {
	w, g, dir := stepSetup(t, "200000", goodAnswer, 200)
	ctx := context.Background()
	path := filepath.Join(dir, "state.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if sent, err := w.step(ctx); err == nil || sent {
		t.Fatal("lost state was initialized by a paying step")
	}
	if err := w.initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := w.initialize(ctx); err == nil {
		t.Fatal("initialization overwrote an existing budget")
	}
	if g.calls.Load() != 0 {
		t.Fatal("initialization submitted work")
	}
}

func TestOwnerCaps(t *testing.T) {
	m := goodEnv(t)
	m["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = "200000000"
	m["DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR"] = "10000000000"
	c, err := loadConfig(envOf(m))
	if err != nil || c.dayBudget != 200000000 || c.total != 10000000000 {
		t.Fatalf("missing R293 limits: %v", err)
	}
	for key, excess := range map[string]string{"DENDRA_WORKLOAD_DAY_BUDGET_UDNDR": "200000001", "DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "10000000001"} {
		t.Run(key, func(t *testing.T) {
			env := goodEnv(t)
			env["DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR"] = "10000000000"
			env[key] = excess
			if _, err := loadConfig(envOf(env)); err == nil {
				t.Fatalf("accepted excess budget %s", key)
			}
		})
	}
	m["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = "4000000"
	m["DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR"] = "20000000"
	c, err = loadConfig(envOf(m))
	if err != nil || c.dayBudget != 4000000 || c.total != 20000000 {
		t.Fatalf("lost lower owner caps: %v", err)
	}
}

func TestReservationMatchesThePricedGateway(t *testing.T) {
	c, err := loadConfig(envOf(goodEnv(t)))
	if err != nil {
		t.Fatal(err)
	}
	if c.jobMax != 100000+4*1000 {
		t.Fatalf("incorrect reserve for one opening and three settlement attempts: %d", c.jobMax)
	}
}

func TestUnreadableIndexStopsAdmission(t *testing.T) {
	for _, code := range []int{200, 503} {
		w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
		base := w.http.Transport
		w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			if code == 503 && strings.HasSuffix(r.URL.Path, "/txs") {
				out := httptest.NewRecorder()
				out.WriteHeader(code)
				return out.Result(), nil
			}
			return base.RoundTrip(r)
		})
		sent, err := w.step(context.Background())
		s, stateErr := loadState(filepath.Join(dir, "state.json"))
		if stateErr != nil {
			t.Fatal(stateErr)
		}
		if code == 503 && (err == nil || sent || g.calls.Load() != 0 || s.Pending != "") {
			t.Fatal("unreadable index admitted work")
		}
		if code == 200 && (err != nil || !sent || g.calls.Load() != 1 || s.Pending == "") {
			t.Fatal("explicit empty index did not admit work", err)
		}
	}
}

func TestCheckpointRequiresBothDebitTotals(t *testing.T) {
	for _, key := range []string{"spent_udndr", "day_spent_udndr"} {
		for _, null := range []bool{false, true} {
			w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
			path := filepath.Join(dir, "state.json")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err = json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			if null {
				doc[key] = nil
			} else {
				delete(doc, key)
			}
			raw, err = json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			sent, err := w.step(context.Background())
			after, readErr := os.ReadFile(path)
			if sent || err == nil || g.calls.Load() != 0 || readErr != nil || !bytes.Equal(raw, after) {
				t.Errorf("incomplete checkpoint accepted or replaced: %s null=%t", key, null)
			}
		}
	}
}

func TestMidnightDuringRPCProbe(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	now := time.Date(2026, 12, 1, 23, 59, 59, 0, time.UTC)
	w.now = func() time.Time { return now }
	base := w.http.Transport
	crossed := false
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/status" {
			s, err := loadState(filepath.Join(dir, "state.json"))
			if err != nil || s.Pending != "" || s.Questions != 0 {
				t.Fatal("charged a question before the local probe completed", err)
			}
			now = now.Add(time.Second)
			crossed = true
		}
		return base.RoundTrip(r)
	})
	sent, err := w.step(context.Background())
	if !crossed || sent || err != nil || g.calls.Load() != 0 {
		t.Fatal("dispatched across UTC midnight", sent, err)
	}
}

type settlementFixture struct {
	missingOpen      bool
	settlementHeight string
}

func installSettlementHistory(t testing.TB, w *workload, foreign *bool) {
	s, err := loadState(filepath.Join(w.cfg.dataDir, "state.json"))
	if err != nil {
		panic(err)
	}
	mockSettlement(t, w, s.Pending, foreign, 95)
}

func mockSettlement(t testing.TB, w *workload, jobID string, foreign *bool, openFee int64) *settlementFixture {
	fixture := &settlementFixture{settlementHeight: "41"}
	network := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		var body string
		key, _ := json.Marshal(fixtureKey)
		signer := string(key)
		if *foreign {
			signer = strings.Replace(signer, "AgAA", "AwAA", 1)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
			body = `{"block":{"header":{"height":"41","time":"2026-12-01T12:03:00Z"}}}`
		case strings.Contains(r.URL.Path, "/account_info/"):
			body = fmt.Sprintf(`{"info":{"address":%q,"sequence":"2","pub_key":%s}}`, testAddress, key)
		case strings.HasSuffix(r.URL.Path, "/txs") && strings.HasPrefix(r.URL.Query().Get("query"), "coin_spent.spender="):
			first := "/dendra.jobs.v1.MsgOpenJob"
			if fixture.missingOpen {
				first = "/cosmos.bank.v1beta1.MsgSend"
			}
			receipts := []any{}
			for i, typ := range []string{first, "/dendra.jobs.v1.MsgSettleSemantic"} {
				amount := "2udndr"
				if i == 1 {
					amount = "3udndr"
				}
				doc := map[string]any{
					"txhash": fmt.Sprintf("%064X", i+1), "code": 0, "timestamp": fmt.Sprintf("2026-12-01T12:0%d:00Z", i+1),
					"events": []any{map[string]any{"type": "coin_spent", "attributes": []any{map[string]string{"key": "spender", "value": testAddress}, map[string]string{"key": "amount", "value": amount}}},
						map[string]any{"type": "coin_received", "attributes": []any{map[string]string{"key": "receiver", "value": testAddress}, map[string]string{"key": "amount", "value": "1000udndr"}}}},
					"tx": map[string]any{"auth_info": map[string]any{"signer_infos": []any{map[string]any{"public_key": json.RawMessage(signer), "sequence": fmt.Sprint(i)}}}, "body": map[string]any{"messages": []any{map[string]string{"@type": typ, "creator": testAddress, "job_id": jobID, "fee": fmt.Sprint(openFee)}}}},
				}
				if i == 0 {
					doc["events"] = append(doc["events"].([]any), map[string]any{"type": "coin_spent", "attributes": []any{map[string]string{"key": "spender", "value": testAddress}, map[string]string{"key": "amount", "value": fmt.Sprintf("%dudndr", openFee)}}})
					doc["height"] = "40"
				} else if fixture.settlementHeight != "" {
					doc["height"] = fixture.settlementHeight
				}
				receipts = append(receipts, doc)
			}
			raw, _ := json.Marshal(map[string]any{"total": "2", "tx_responses": receipts})
			body = searched(t, r, string(raw))
		default:
			return network.RoundTrip(r)
		}
		return &http.Response{StatusCode: 200, Header: r.Header.Clone(), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return fixture
}

func TestLegacyOccurrenceNeedsAnIdentifiedArchive(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "state.json")
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Pending, s.PendingOccurrence, s.Questions, s.Next = "unresolved", "original-occurrence", 1, 1
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}
	foreign := false
	installSettlementHistory(t, w, &foreign)
	if sent, err := w.step(context.Background()); err != nil || sent || g.calls.Load() != 0 {
		t.Fatalf("indexed sentinel released the legacy reservation: sent=%t err=%v", sent, err)
	}
	if err := recoverArchive(dir, nil); err == nil {
		t.Fatal("recovered a legacy payment without its archived reply")
	}
	line := answerLine{Time: "2026-12-01T10:00:00Z", ID: "p", Occurrence: s.PendingOccurrence, JobID: "original-job", Answer: "yes"}
	if err := archiveAnswer(dir, line); err != nil {
		t.Fatal(err)
	}
	reserved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "answers-2026-12-01.jsonl")
	row, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	for _, evidence := range [][]byte{row[:len(row)/2], bytes.Replace(row, []byte(line.Occurrence), []byte("different"), 1), bytes.Repeat(row, 2)} {
		if err := os.WriteFile(archive, evidence, 0600); err != nil {
			t.Fatal(err)
		}
		if err := recoverArchive(dir, nil); err == nil {
			t.Fatal("attached a legacy job without unique matching evidence")
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, reserved) {
			t.Fatal("inconclusive recovery changed the legacy reservation", err)
		}
	}
	detached := bytes.Replace(reserved, []byte(`"pending":"unresolved"`), []byte(`"pending":""`), 1)
	if _, err := decodeState(detached); err == nil {
		t.Fatal("orphaned legacy occurrence accepted as an idle budget")
	}
	if err := os.WriteFile(archive, row, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := recoverArchive(dir, nil); err != nil {
			t.Fatal(err)
		}
		s, err = loadState(path)
		if err != nil || s.Pending != line.JobID || s.PendingOccurrence != "" || s.Questions != 1 || s.Next != 1 || s.Spent != 100 || s.DaySpent != 100 {
			t.Fatal("wrong legacy reservation after archive recovery", s, err)
		}
	}
}

func TestRecoverArchivesForTwoWorkers(t *testing.T) {
	_, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	path := filepath.Join(dir, "state.json")
	s, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Version, s.Questions = 4, 2
	for i, id := range []string{"worker-a", "worker-b"} {
		line := &answerLine{Time: "2026-12-01T12:00:00Z", ID: "prompt", Occurrence: id, JobID: id, Answer: id}
		slot := jobSlot{Pending: id, Reservation: 100, Unarchived: line, Active: &workloadobs.Job{
			JobID: id, ID: line.ID, Fee: 100, Stages: map[string]workloadobs.Stage{},
		}}
		if i == 0 {
			s.jobSlot = slot
		} else {
			s.Slots[i] = slot
		}
	}
	if err := saveState(path, s); err != nil {
		t.Fatal(err)
	}
	// The second worker tore its append before the first finished.
	raw, err := json.Marshal(s.Slots[1].Unarchived)
	if err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "answers-2026-12-01.jsonl")
	if err := os.WriteFile(archive, raw[:len(raw)-3], 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := recoverArchive(dir, nil); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"worker-a", "worker-b"} {
		s, err := loadWorker(path, i)
		if err != nil || s.Pending != id || s.Unarchived != nil || s.Questions != 2 || s.Reservation != 100 {
			t.Fatal("archive recovery changed a worker reservation", i, s, err)
		}
	}
	got, err := os.ReadFile(archive)
	if err != nil || bytes.Count(got, []byte{'\n'}) != 2 || g.calls.Load() != 0 {
		t.Fatalf("expected one reply per worker without a dispatch: %s %v", got, err)
	}
}

func TestDebitsWhileHeadAdvances(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	base := w.http.Transport
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		switch {
		case strings.Contains(r.URL.Path, "/account_info/"):
			if r.Header.Get("x-cosmos-block-height") != "41" {
				t.Error("account read missed block 41")
			}
			out.Header().Set("x-cosmos-block-height", "41")
			fmt.Fprintf(out, `{"info":{"address":%q,"sequence":"0"}}`, testAddress)
		case strings.HasSuffix(r.URL.Path, "/txs"):
			out.Header().Set("x-cosmos-block-height", "41")
			if r.Header.Get("x-cosmos-block-height") != "41" {
				t.Error("transaction search missed block 41")
			}
			// Block 42 committed after the head read and contains a new opening.
			if !strings.Contains(r.URL.Query().Get("query"), "tx.height <= 41") {
				out.WriteString(`{"total":"1","tx_responses":[]}`)
			} else {
				out.WriteString(`{"total":"0","tx_responses":[]}`)
			}
		default:
			return base.RoundTrip(r)
		}
		return out.Result(), nil
	})
	h, err := w.debits(context.Background(), "2026-12-01", "")
	if err != nil || h.head != 41 || h.total != 0 {
		t.Fatal("mixed history heights", h, err)
	}
}

// Five openings can reuse the same 100 udndr of escrow within a 105 udndr UTC
// budget. Each costs one udndr of gas, even after its escrow has been returned.
func TestNetDailyBudgetWithRepeatedRefunds(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	w.cfg.dayBudget = 105
	day := w.now().UTC().Format(time.DateOnly)
	s := state{Day: day}
	h := history{indexed: workloadbudget.History{Head: 1, Time: w.now(), Openings: map[string]workloadbudget.Opening{}}}
	proofs := workloadbudget.Refunds{}
	observe := func(want int64) {
		t.Helper()
		if err := h.indexed.InspectOpenings(context.Background(), nil, testAddress, proofs, "", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.observe(day, h); err != nil {
			t.Fatal(err)
		}
		if s.DaySpent != want || s.DaySpent > w.cfg.dayBudget {
			t.Fatalf("net daily spend %d, want %d (cap %d)", s.DaySpent, want, w.cfg.dayBudget)
		}
	}
	for i := int64(0); i < 5; i++ {
		if why := w.decide(&s, 10000, 101); why != "" {
			t.Fatalf("opening %d: %s", i+1, why)
		}
		id := fmt.Sprint(i)
		h.indexed.Head++
		h.indexed.Openings[id] = workloadbudget.Opening{Hash: id, Day: day, Height: h.indexed.Head, Fee: 100, Debit: 101}
		h.today += 101
		h.total += 101
		observe(i + 101)
		if w.decide(&s, 10000, 101) == "" {
			t.Fatal("admitted another opening before the refund")
		}
		h.indexed.Head++
		proofs[id] = h.indexed.Head
		observe(i + 1)
	}
	if s.DayGross != 505 || w.decide(&s, 10000, 100) != "" || w.decide(&s, 10000, 101) == "" {
		t.Fatal("same-day refunds crossed the daily budget or failed to restore allowance", s)
	}
}

func TestSettlementHistoryPages(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	base := w.http.Transport
	count, pages := 251, 0
	changedOpening := false
	key, _ := json.Marshal(fixtureKey)
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		switch {
		case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
			fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":"2026-12-01T12:00:00Z"}}}`, count)
		case strings.Contains(r.URL.Path, "/account_info/"):
			fmt.Fprintf(out, `{"info":{"address":%q,"sequence":"%d","pub_key":%s}}`, testAddress, count, key)
		case strings.HasSuffix(r.URL.Path, "/txs"):
			pages++
			from, to := searchedBlocks(t, r)
			first, last := int(from), int(to)
			if first < 1 || last > count {
				t.Fatal("unbound history query", first, last)
			}
			var rows []string
			for i := first - 1; i < min(first+99, last); i++ {
				body := "{}"
				if i == 0 {
					body = fmt.Sprintf(`{"messages":[{"@type":"/dendra.jobs.v1.MsgOpenJob","creator":%q,"job_id":"old","fee":"1"}]}`, testAddress)
					if changedOpening {
						body = "{}"
					}
				}
				rows = append(rows, fmt.Sprintf(`{"txhash":"%064X","height":"%d","timestamp":"2026-12-01T11:00:00Z","code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"1udndr"}]}],"tx":{"body":%s,"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"%d"}]}}}`, i+1, i+1, testAddress, body, key, i))
			}
			fmt.Fprintf(out, `{"total":"%d","tx_responses":[%s]}`, last-first+1, strings.Join(rows, ","))
		default:
			return base.RoundTrip(r)
		}
		return out.Result(), nil
	})
	for turn := 0; turn < 3; turn++ {
		pages = 0
		started := time.Now()
		h, err := w.debits(context.Background(), "2026-12-01", fmt.Sprint(turn))
		if err != nil || h.total != int64(count) {
			t.Fatal("incomplete signer history", h.total, err)
		}
		t.Logf("%d receipts, %d index reads, %v", count, pages, time.Since(started))
		if turn > 0 && pages != 1 {
			t.Fatal("repeated historical pages inside the signing window", pages)
		}
		count++
	}

	pages = 0
	h, err := w.debits(context.Background(), "2026-12-01", "old")
	if err != nil || pages > 2 || h.cost != 1 || len(h.receipts) != 1 || h.indexed.OpenFees["old"] != 1 {
		t.Fatal("missing historical opening", h.cost, pages, err)
	}
	// A changed result on the historical opening's page cannot justify payment.
	changedOpening = true
	if _, err = w.debits(context.Background(), "2026-12-01", "old"); err == nil {
		t.Fatal("accepted inconsistent historical opening evidence")
	}
	pages = 0
	h, err = w.debits(context.Background(), "2026-12-01", "old")
	if err != nil || pages < 4 || h.total != int64(count) || h.cost != 0 {
		t.Fatal("changed prefix was not rebuilt from the complete sequence", pages, h.cost, err)
	}
}
