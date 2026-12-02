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
	"sync/atomic"
	"testing"
	"time"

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
		{"interval below a minute", func(m map[string]string) { m["DENDRA_WORKLOAD_INTERVAL_SECONDS"] = "59" }, "below 60"},
		{"zero budget", func(m map[string]string) { m["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = "0" }, "above zero"},
		{"negative floor", func(m map[string]string) { m["DENDRA_WORKLOAD_FLOOR_UDNDR"] = "-1" }, "above zero"},
		{"day budget above the total", func(m map[string]string) { m["DENDRA_WORKLOAD_DAY_BUDGET_UDNDR"] = "30000001" }, "above"},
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
	for _, k := range []string{"DENDRA_WORKLOAD_INTERVAL_SECONDS", "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR",
		"DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR", "DENDRA_WORKLOAD_FLOOR_UDNDR"} {
		delete(m, k)
	}
	c, err := loadConfig(envOf(m))
	if err != nil {
		t.Fatal(err)
	}
	// R276: about 144 questions a day, 5 DNDR a day at most, 30 DNDR in all; the floor is 0.1 DNDR.
	if c.interval != 600*time.Second || c.dayBudget != 5000000 || c.total != 30000000 || c.floor != 100000 {
		t.Fatalf("defaults %+v", c)
	}
	if got := dndr(c.total); got != "30 DNDR (30000000 udndr)" {
		t.Fatalf("dndr %q", got)
	}
}

func TestPromptsAreComplete(t *testing.T) {
	ps, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) < 10 {
		t.Fatalf("only %d questions", len(ps))
	}
}

func newWorkload(t *testing.T, cfg config, at *time.Time) *workload {
	t.Helper()
	ps, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	return &workload{cfg: cfg, prompts: ps, http: http.DefaultClient, now: func() time.Time { return *at }, logf: t.Logf}
}

func TestDecide(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	w := newWorkload(t, config{address: testAddress, dayBudget: 1000, total: 1 << 40, floor: 500}, &at)
	var s state
	if why := w.decide(&s, 10000); why != "" || s.DayStart != 10000 || s.Day != "2026-12-01" {
		t.Fatalf("a funded key at the start of the day is refused (%q) or the day is not set (%+v)", why, s)
	}
	if why := w.decide(&s, 9001); why != "" {
		t.Fatalf("999 of 1000 spent is refused: %q", why)
	}
	if why := w.decide(&s, 9000); !strings.Contains(why, "budget") {
		t.Fatalf("the spent budget does not stop: %q", why)
	}
	// The owner funds the key in the day: the 1000 already spent stay spent, the budget does not grow.
	if why := w.decide(&s, 20000); !strings.Contains(why, "budget") || s.DayStart != 20000 || s.DayCarried != 1000 {
		t.Fatalf("a funding during the day forgives the spend: %q %+v", why, s)
	}
	if why := w.decide(&s, 499); !strings.HasPrefix(why, "alert: ") {
		t.Fatalf("below the floor is not an alert: %q", why)
	}
	// The next UTC day starts again from the balance of that moment.
	s = state{Day: "2026-12-01", DayStart: 10000, Last: 10000, Questions: maxQuestionsPerDay, Next: 3}
	if why := w.decide(&s, 9000); !strings.Contains(why, "budget") {
		t.Fatalf("want the budget first, got %q", why)
	}
	at = at.Add(24 * time.Hour)
	if why := w.decide(&s, 9000); why != "" || s.DayStart != 9000 || s.Questions != 0 || s.Next != 3 || s.Spent != 1000 {
		t.Fatalf("the next day does not start again: %q %+v", why, s)
	}
	s.Questions = maxQuestionsPerDay
	if why := w.decide(&s, 9000); !strings.Contains(why, "questions") {
		t.Fatalf("the questions of a day are not bounded: %q", why)
	}
}

func TestTheTotalBudgetStopsAcrossDays(t *testing.T) {
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	w := newWorkload(t, config{address: testAddress, dayBudget: 1000, total: 2500, floor: 1}, &at)
	var s state
	bal := int64(100000)
	for day := 0; day < 2; day++ {
		if why := w.decide(&s, bal); why != "" {
			t.Fatalf("day %d starts refused: %q", day, why)
		}
		bal -= 1000
		if why := w.decide(&s, bal); !strings.Contains(why, "day's budget") {
			t.Fatalf("day %d: want the day's budget, got %q", day, why)
		}
		at = at.Add(24 * time.Hour)
	}
	// Third day: 2000 of 2500 spent, a funding comes, 500 more are spent: the total stops, whatever the day.
	if why := w.decide(&s, bal+50000); why != "" || s.Spent != 2000 {
		t.Fatalf("third day: %q %+v", why, s)
	}
	if why := w.decide(&s, bal+49500); !strings.Contains(why, "total budget") {
		t.Fatalf("the total budget does not stop: %q %+v", why, s)
	}
	at = at.Add(24 * time.Hour)
	if why := w.decide(&s, bal+49500); !strings.Contains(why, "total budget") {
		t.Fatalf("the total budget is forgotten on a new day: %q %+v", why, s)
	}
}

func restServer(t *testing.T, body string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/balances/"+testAddress+"/by_denom") || r.URL.Query().Get("denom") != "udndr" {
			http.NotFound(rw, r)
			return
		}
		rw.WriteHeader(status)
		fmt.Fprint(rw, body)
	}))
	t.Cleanup(srv.Close)
	return srv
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
	srv   *httptest.Server
	calls atomic.Int32
	auth  atomic.Value
	body  atomic.Value
}

func newGateway(t *testing.T, answer string, status int) *gateway {
	t.Helper()
	g := &gateway{}
	g.srv = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Method != http.MethodPost {
			http.NotFound(rw, r)
			return
		}
		g.calls.Add(1)
		g.auth.Store(r.Header.Get("Authorization"))
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		g.body.Store(b)
		rw.WriteHeader(status)
		fmt.Fprint(rw, answer)
	}))
	t.Cleanup(g.srv.Close)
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
	w := newWorkload(t, config{gateway: g.srv.URL, rest: rest.URL, apiKey: "k3y", address: testAddress,
		dayBudget: 1000, total: 1 << 40, floor: 500, dataDir: dir}, &at)
	return w, g, dir
}

func TestStepSendsOneQuestionAndWritesTheAnswer(t *testing.T) {
	w, g, dir := stepSetup(t, "10000", goodAnswer, 200)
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
	raw, err := os.ReadFile(filepath.Join(dir, "answers-2026-12-01.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var line answerLine
	if err := json.Unmarshal(raw, &line); err != nil {
		t.Fatal(err)
	}
	if line.ID != "capital-france" || !line.Match || line.JobID != "j-1" || line.CostUdnr == nil || *line.CostUdnr != 1234 {
		t.Fatalf("answer line %+v", line)
	}
	s, _ := loadState(filepath.Join(dir, "state.json"))
	if s.Questions != 1 || s.Next != 1 || s.DayStart != 10000 {
		t.Fatalf("state %+v", s)
	}
}

func TestStepSendsNothingBelowTheFloorOrPastTheBudget(t *testing.T) {
	w, g, _ := stepSetup(t, "499", goodAnswer, 200)
	if sent, err := w.step(context.Background()); sent || err != nil || g.calls.Load() != 0 {
		t.Fatalf("below the floor: sent %v err %v calls %d", sent, err, g.calls.Load())
	}
	w, g, dir := stepSetup(t, "9000", goodAnswer, 200)
	if err := saveState(filepath.Join(dir, "state.json"), state{Day: "2026-12-01", DayStart: 10000, Last: 9500}); err != nil {
		t.Fatal(err)
	}
	if sent, err := w.step(context.Background()); sent || err != nil || g.calls.Load() != 0 {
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
	raw, _ := os.ReadFile(filepath.Join(dir, "answers-2026-12-01.jsonl"))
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
