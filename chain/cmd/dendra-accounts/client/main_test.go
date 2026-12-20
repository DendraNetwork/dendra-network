package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

var testAddress = mustAddress("dendra")

func mustAddress(hrp string) string {
	a, err := bech32.ConvertAndEncode(hrp, []byte("0123456789abcdefghij"))
	if err != nil {
		panic(err)
	}
	return a
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func goodEnv(t *testing.T) map[string]string {
	t.Helper()
	keyFile := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(keyFile, []byte("k3y-of-the-workload-gateway\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"DENDRA_WORKLOAD_RPC":      "http://rpc",
		"DENDRA_WORKLOAD_APPROVAL": "1:2:3",
		"DENDRA_FEE":               "100000", "DENDRA_GAS_RESERVE_UDNDR": "1000",
		"DENDRA_WORKLOAD_TARGET_PERCENT":     "50",
		"DENDRA_WORKLOAD_JOBS_PER_MINER":     "168",
		"DENDRA_WORKLOAD_GATEWAY":            "http://workload-gateway:8651",
		"DENDRA_WORKLOAD_REST":               "http://node:1317",
		"DENDRA_WORKLOAD_API_KEY_FILE":       keyFile,
		"DENDRA_WORKLOAD_ADDRESS":            testAddress,
		"DENDRA_WORKLOAD_INTERVAL_SECONDS":   "600",
		"DENDRA_WORKLOAD_DAY_BUDGET_UDNDR":   "5000000",
		"DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "30000000",
		"DENDRA_WORKLOAD_FLOOR_UDNDR":        "100000",
		"DENDRA_WORKLOAD_DATA_DIR":           t.TempDir(),
	}
}

func TestTheAddressOfTheTestsIsValid(t *testing.T) {
	if _, err := loadConfig(envOf(goodEnv(t))); err != nil {
		t.Fatalf("the good environment is refused: %v", err)
	}
}

func TestConfigRefusals(t *testing.T) {
	cases := []struct {
		name string
		edit func(m map[string]string)
		want string
	}{
		{"zero interval", func(m map[string]string) { m["DENDRA_WORKLOAD_INTERVAL_SECONDS"] = "0" }, "above zero"},
		{"zero budget", func(m map[string]string) { m["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = "0" }, "above zero"},
		{"missing floor", func(m map[string]string) { delete(m, "DENDRA_WORKLOAD_FLOOR_UDNDR") }, "100000"},
		{"low floor", func(m map[string]string) { m["DENDRA_WORKLOAD_FLOOR_UDNDR"] = "99999" }, "100000"},
		{"negative floor", func(m map[string]string) { m["DENDRA_WORKLOAD_FLOOR_UDNDR"] = "-1" }, "100000"},
		{"day budget of spaces then letters", func(m map[string]string) { m["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = " 5e6" }, "above zero"},
		{"key in the environment", func(m map[string]string) {
			delete(m, "DENDRA_WORKLOAD_API_KEY_FILE")
			m["DENDRA_WORKLOAD_API_KEY"] = "k3y"
		}, "never an environment variable"},
		{"key twice", func(m map[string]string) { m["DENDRA_WORKLOAD_API_KEY"] = "k3y" }, "both set"},
		{"address of another chain", func(m map[string]string) {
			m["DENDRA_WORKLOAD_ADDRESS"] = mustAddress("cosmos")
		}, "not an account address"},
		{"gateway not a URL", func(m map[string]string) { m["DENDRA_WORKLOAD_GATEWAY"] = "workload-gateway:8651" }, "not an http URL"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := goodEnv(t)
			c.edit(m)
			_, err := loadConfig(envOf(m))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want a refusal with %q, got %v", c.want, err)
			}
		})
	}
}

func TestTheDefaultsAreTheOwnersDecision(t *testing.T) {
	m := goodEnv(t)
	delete(m, "DENDRA_WORKLOAD_INTERVAL_SECONDS")
	c, err := loadConfig(envOf(m))
	if err != nil {
		t.Fatal(err)
	}
	// The explicit lower spending limits survive the new throughput defaults.
	if c.concurrency != 1 || c.minTokens != 256 || c.maxTokens != 256 || c.questionLimit != 1440 || c.interval != 600*time.Second || c.dayBudget != 5000000 || c.total != 30000000 || c.floor != 100000 {
		t.Fatalf("defaults %+v", c)
	}
	if got := dndr(c.total); got != "30 DNDR (30000000 udndr)" {
		t.Fatalf("dndr %q", got)
	}
}

func newWorkload(t *testing.T, cfg config, at *time.Time) *workload {
	t.Helper()
	return &workload{cfg: cfg, prompts: requestForms, http: http.DefaultClient, now: func() time.Time { return *at }, logf: t.Logf}
}

func TestDecide(t *testing.T) {
	w := workload{cfg: config{questionLimit: maxQuestionsPerDay, jobMax: 250, dayBudget: 1000, total: 2500, floor: 500}}
	s := state{Day: "2026-12-01", Spent: 2250, DaySpent: 750}
	if why := w.decide(&s, 10000, w.cfg.jobMax); why != "" {
		t.Fatalf("exactly covered job: %s", why)
	}
	s.Spent++
	if why := w.decide(&s, 10000, w.cfg.jobMax); !strings.Contains(why, "total") {
		t.Fatal(why)
	}
	s.Spent = 2250
	s.DaySpent++
	if why := w.decide(&s, 10000, w.cfg.jobMax); !strings.Contains(why, "day") {
		t.Fatal(why)
	}
	if err := s.observe("2026-12-02", history{total: 2350, today: 100}); err != nil || s.Spent != 2350 || s.DaySpent != 100 {
		t.Fatal(s, err)
	}
	s.Questions = maxQuestionsPerDay
	s.Spent = 1000
	if why := w.decide(&s, 10000, w.cfg.jobMax); !strings.Contains(why, "question limit") {
		t.Fatal(why)
	}
	// A question another worker holds counts against today's limit before its outcome is checkpointed.
	s.Questions = maxQuestionsPerDay - 1
	if why := w.decide(&s, 10000, w.cfg.jobMax); why != "" {
		t.Fatalf("one question left: %s", why)
	}
	s.Slots = map[int]jobSlot{1: {QuotaHeld: true, Active: &workloadobs.Job{BudgetDay: "2026-12-02"}}}
	if why := w.decide(&s, 10000, w.cfg.jobMax); !strings.Contains(why, "question limit") {
		t.Fatal("a question held by another worker was not counted", why)
	}
	s.Slots[1].Active.BudgetDay = "2026-12-01"
	if why := w.decide(&s, 10000, w.cfg.jobMax); why != "" {
		t.Fatalf("a question held from a previous day counted today: %s", why)
	}
	s.Slots = nil
	if why := w.decide(&s, 499, w.cfg.jobMax); !strings.HasPrefix(why, "alert:") {
		t.Fatal(why)
	}
}

// Run the REST and gateway handlers in memory. Requests still use the driver's HTTP client.
type endpoint struct {
	URL     string
	handler http.Handler
}

func (e endpoint) respond(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, r)
	return rec.Result(), nil
}

func restServer(t *testing.T, body string, status int) *endpoint {
	t.Helper()
	srv := &endpoint{"http://rest", http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		if strings.HasSuffix(r.URL.Path, "/blocks/latest") {
			fmt.Fprint(rw, `{"block":{"header":{"height":"41","time":"2026-12-01T12:00:00Z"}}}`)
			return
		}
		if strings.Contains(r.URL.Path, "/account_info/") {
			fmt.Fprintf(rw, `{"info":{"address":%q,"sequence":"0"}}`, testAddress)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/txs") {
			fmt.Fprint(rw, `{"total":"0","tx_responses":[]}`)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/balances/"+testAddress+"/by_denom") || r.URL.Query().Get("denom") != "udndr" {
			http.NotFound(rw, r)
			return
		}
		rw.WriteHeader(status)
		fmt.Fprint(rw, body)
	})}
	return srv
}

func modelFixture(r *http.Request, fee int64) *http.Response {
	out := httptest.NewRecorder()
	out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
	switch {
	case strings.HasSuffix(r.URL.Path, "/avail_challenge"):
		out.WriteString(`{"avail_epoch_blocks":"10"}`)
	case strings.HasSuffix(r.URL.Path, "/txs") && strings.Contains(r.URL.Query().Get("query"), "MsgProveAvailability"):
		out.WriteString(`{"total":"1","tx_responses":[{"height":"40","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgProveAvailability","miner_id":"dendra1miner"}]}}}]}`)
	case strings.HasSuffix(r.URL.Path, "/current_models"):
		fmt.Fprintf(out, `{"height":"41","embedder":{"model":{"id":"vec"}},"work":[{"model":{"id":"m","kind":"MODEL_KIND_TEXT","min_mem_mb":"8192","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1","min_job_fee_udndr":"%d"}}]}`, fee)
	case strings.HasSuffix(r.URL.Path, "/miner"):
		out.WriteString(`{"miner":[{"miner_id":"dendra1miner","served":[{"model_id":"m","since_height":"1"},{"model_id":"vec","since_height":"1"}]}],"pagination":{}}`)
	case r.URL.Path == "/status":
		out.WriteString(`{"result":{"sync_info":{"latest_block_height":"41"}}}`)
	default:
		return nil
	}
	return out.Result()
}

func TestReadBalance(t *testing.T) {
	cases := []struct {
		body   string
		status int
		want   int64
		ok     bool
	}{
		{`{"balance":{"denom":"udndr","amount":"123"}}`, 200, 123, true},
		{`{"balance":{"denom":"udndr","amount":"0"}}`, 200, 0, true},
		{`{"balance":{"denom":"uatom","amount":"123"}}`, 200, 0, false},
		{`{"balance":{"amount":"123"}}`, 200, 0, false},
		{`{"balance":{"denom":"udndr","amount":"99999999999999999999"}}`, 200, 0, false},
		{`{"balance":{"denom":"udndr","amount":"-5"}}`, 200, 0, false},
		{`{"balance":null}`, 200, 0, false},
		{`not json`, 200, 0, false},
		{`{"balance":{"denom":"udndr","amount":"123"}}`, 500, 0, false},
	}
	for _, c := range cases {
		srv := restServer(t, c.body, c.status)
		at := time.Now()
		w := newWorkload(t, config{address: testAddress, rest: srv.URL}, &at)
		w.http = &http.Client{Transport: roundTrip(srv.respond)}
		got, err := w.readBalance(context.Background())
		if c.ok && (err != nil || got != c.want) {
			t.Fatalf("%s: want %d, got %d %v", c.body, c.want, got, err)
		}
		if !c.ok && err == nil {
			t.Fatalf("%s (HTTP %d): read as %d", c.body, c.status, got)
		}
	}
}

type gateway struct {
	srv   *endpoint
	calls atomic.Int32
	jobID atomic.Value
	auth  atomic.Value
	body  atomic.Value
}

func newGateway(t *testing.T, answer string, status int) *gateway {
	t.Helper()
	g := &gateway{}
	g.srv = &endpoint{"http://gateway", http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/workload/identity" {
			fmt.Fprint(rw, `{"generation":"0123456789abcdef0123456789abcdef"}`)
			return
		}
		if r.URL.Path == "/internal/workload/ack" {
			rw.WriteHeader(200)
			return
		}
		if r.URL.Path != "/internal/workload/chat/completions" || r.Method != http.MethodPost {
			http.NotFound(rw, r)
			return
		}
		g.calls.Add(1)
		g.auth.Store(r.Header.Get("Authorization"))
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		g.body.Store(b)
		rw.WriteHeader(status)
		var doc map[string]any
		if json.Unmarshal([]byte(answer), &doc) != nil {
			fmt.Fprint(rw, answer)
			return
		}
		id := r.Header.Get("X-Dendra-Job")
		g.jobID.Store(id)
		if d, ok := doc["dendra"].(map[string]any); ok {
			d["job_id"] = id
		}
		if _, ok := doc["workload"]; !ok {
			doc["workload"] = map[string]any{"job_id": id}
		} else {
			doc["workload"].(map[string]any)["job_id"] = id
		}
		json.NewEncoder(rw).Encode(doc)
	})}
	return g
}

const goodAnswer = `{"model":"m","choices":[{"message":{"role":"assistant","content":"The capital is paris."}}],` +
	`"dendra":{"job_id":"j-1","miner_id":"dendra1miner","cost_udndr":1234}}`

func stepSetup(t *testing.T, balance string, answer string, status int) (*workload, *gateway, string) {
	t.Helper()
	rest := restServer(t, `{"balance":{"denom":"udndr","amount":"`+balance+`"}}`, 200)
	g := newGateway(t, answer, status)
	dir := t.TempDir()
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	w := newWorkload(t, config{concurrency: 1, unservedBlocks: 120, questionLimit: maxQuestionsPerDay, minTokens: 256, maxTokens: 256, gateway: g.srv.URL, rest: rest.URL, apiKey: "k3y", address: testAddress,
		dayBudget: 1000, total: 30000000, floor: 500, dataDir: dir, targetPercent: 50, jobsPerMiner: 168}, &at)
	installTestApproval(t, w)
	w.cfg.jobMax = 100
	w.cfg.fee = 100
	w.cfg.rpc = "http://rpc"
	w.put = func(ctx context.Context, j *workloadobs.Job) error {
		return writeJSON(filepath.Join(dir, "fixture-observation.json"), j)
	}
	w.http = workloadHTTP(roundTrip(func(r *http.Request) (*http.Response, error) {
		if out := modelFixture(r, w.cfg.fee); out != nil {
			return out, nil
		}
		if r.URL.Host == "rest" {
			return rest.respond(r)
		}
		return g.srv.respond(r)
	}))
	if err := saveState(filepath.Join(dir, "state.json"), state{Version: 2, Address: testAddress, Day: "2026-12-01"}); err != nil {
		t.Fatal(err)
	}
	return w, g, dir
}

var measuredAnswer = strings.Replace(goodAnswer, `"model":"m"`, `"model":"m","workload":{"first_token_at":"2026-12-01T12:00:00Z","input_tokens":17,"output_tokens":2,"tokens_per_second":7.5,"miner_id":"dendra1miner"}`, 1)

func TestStepSendsOneQuestionAndWritesTheAnswer(t *testing.T) {

	w, g, dir := stepSetup(t, "10000", measuredAnswer, 200)
	sent, err := w.step(context.Background())
	if err != nil || !sent || g.calls.Load() != 1 {
		t.Fatalf("sent %v, err %v, calls %d", sent, err, g.calls.Load())
	}
	if a := g.auth.Load(); a != "Bearer k3y" {
		t.Fatalf("authorization %v", a)
	}
	b := g.body.Load().(map[string]any)
	if b["max_tokens"] != float64(maxTokens) {
		t.Fatalf("max_tokens %v", b["max_tokens"])
	}
	raw, err := os.ReadFile(filepath.Join(dir, "fixture-observation.json"))
	if err != nil {
		t.Fatal(err)
	}
	var line workloadobs.Job
	if err := json.Unmarshal(raw, &line); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(w.prompts, func(p prompt) bool { return line.ID == p.ID }) || line.Family != requestFamily ||
		line.Prompt != sentQuestion(g) || line.Expect != "" || line.Match == nil || !*line.Match || line.JobID == "" || line.Cost != nil {
		t.Fatalf("answer line %+v", line)
	}
	if line.Stages["send"].Time == nil || line.FirstTokenAt == nil || line.FinishedAt == nil || line.FirstTokenAt.Before(line.Time) || line.FinishedAt.Before(*line.FirstTokenAt) || line.InputTokens == nil || *line.InputTokens != 17 || line.OutputTokens == nil || *line.OutputTokens != 2 || line.TokensPerSecond == nil || *line.TokensPerSecond != 7.5 || line.MinerID != "dendra1miner" {
		t.Fatal("missing measurements in stored job", line)
	}
	s, _ := loadState(filepath.Join(dir, "state.json"))
	if s.Questions != 1 || s.Pending != line.JobID {
		t.Fatalf("state %+v", s)
	}
}

func TestStepSendsNothingBelowTheFloorOrPastTheBudget(t *testing.T) {
	w, g, _ := stepSetup(t, "499", goodAnswer, 200)
	if sent, err := w.step(context.Background()); sent || err != nil || g.calls.Load() != 0 {
		t.Fatalf("below the floor: sent %v err %v calls %d", sent, err, g.calls.Load())
	}
	w, g, dir := stepSetup(t, "9000", goodAnswer, 200)
	if err := saveState(filepath.Join(dir, "state.json"), state{Version: 2, Address: testAddress, Day: "2026-12-01", DaySpent: 1000, Spent: 1000}); err != nil {
		t.Fatal(err)
	}
	if sent, err := w.step(context.Background()); sent || err == nil || g.calls.Load() != 0 {
		t.Fatalf("past the budget: sent %v err %v calls %d", sent, err, g.calls.Load())
	}
}

func TestStepSendsNothingOnAnUnreadBalance(t *testing.T) {
	w, g, _ := stepSetup(t, "not-a-number", goodAnswer, 200)
	if sent, err := w.step(context.Background()); sent || err != nil || g.calls.Load() != 0 {
		t.Fatalf("an unread balance sends: sent %v err %v calls %d", sent, err, g.calls.Load())
	}
}

func TestAFailedQuestionIsCountedAndNeverHidesTheKey(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", `{"error":{"message":"no miner"}}`, 503)
	if sent, err := w.step(context.Background()); !sent || err != nil || g.calls.Load() != 1 {
		t.Fatalf("sent %v err %v calls %d", sent, err, g.calls.Load())
	}
	s, _ := loadState(filepath.Join(dir, "state.json"))
	if s.Questions != 1 {
		t.Fatalf("a failed question is not counted: %+v", s)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "fixture-observation.json"))
	if !strings.Contains(string(raw), "HTTP 503") || strings.Contains(string(raw), "k3y") {
		t.Fatalf("answer line %s", raw)
	}
}

func TestACorruptStateStops(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.step(context.Background()); err == nil || g.calls.Load() != 0 {
		t.Fatalf("a corrupt state is read as empty: err %v calls %d", err, g.calls.Load())
	}
}

func TestAmountsAreWrittenInDNDRFirst(t *testing.T) {
	for in, want := range map[int64]string{
		0: "0 DNDR (0 udndr)", 1: "0.000001 DNDR (1 udndr)", 100000: "0.1 DNDR (100000 udndr)",
		5000000: "5 DNDR (5000000 udndr)", 30000000: "30 DNDR (30000000 udndr)", 12550: "0.01255 DNDR (12550 udndr)",
	} {
		if got := dndr(in); got != want {
			t.Errorf("dndr(%d) = %q, want %q", in, got, want)
		}
	}
}

func installTestApproval(t *testing.T, w *workload) {
	t.Helper()
	w.cfg.approvalPath = filepath.Join(w.cfg.dataDir, "daily-limit")
	if err := os.WriteFile(w.cfg.approvalPath, []byte("1000"), 0600); err != nil {
		t.Fatal(err)
	}
	var err error
	w.cfg.approval, err = approvalStamp(w.cfg.approvalPath)
	if err != nil {
		t.Fatal(err)
	}
}
func TestWithdrawnApproval(t *testing.T) {
	w, g, _ := stepSetup(t, "10000", goodAnswer, 200)
	// An open descriptor models Docker's bind of the original inode after the owner replaces it.
	path := filepath.Join(w.cfg.dataDir, "daily-limit")

	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	w.cfg.approvalPath = fmt.Sprintf("/proc/self/fd/%d", file.Fd())
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if sent, _ := w.step(context.Background()); sent || g.calls.Load() != 0 {
		t.Fatal("spent after withdrawal")
	}
}

func TestApprovalWithdrawnBeforeDispatch(t *testing.T) {
	w, g, _ := stepSetup(t, "10000", goodAnswer, 200)
	put := w.put
	w.put = func(ctx context.Context, j *workloadobs.Job) error {
		if err := put(ctx, j); err != nil {
			return err
		}
		return os.Remove(w.cfg.approvalPath)
	}
	sent, err := w.step(context.Background())
	if sent || g.calls.Load() != 0 {
		t.Fatal("spent after withdrawal during admission")
	}
	if !os.IsNotExist(err) {
		t.Fatalf("dispatch did not report withdrawn approval: %v", err)
	}
}
