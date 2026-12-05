package selftest

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
)

func TestAggregateThreeAnswers(t *testing.T) {
	r := func(states ...string) []Result {
		var out []Result
		for _, s := range states {
			out = append(out, Result{State: s})
		}
		return out
	}
	for _, c := range []struct {
		in   []Result
		want int
	}{{nil, ExitUnmeasured}, {r(OK, OK), ExitOK}, {r(OK, KO, Unmeasured), ExitKO}, {r(OK, Unmeasured), ExitUnmeasured},
		{r(OK, "fine"), ExitUnmeasured}} {
		if got := Aggregate(c.in); got != c.want {
			t.Fatalf("%v: %d, want %d", c.in, got, c.want)
		}
	}
	if c := Counts(r(OK, "fine", KO)); c[OK] != 1 || c[KO] != 1 || c[Unmeasured] != 1 {
		t.Fatal(c)
	}
}

func TestParseOnly(t *testing.T) {
	got, err := ParseOnly(" c5 ,C9,,c13")
	if err != nil || len(got) != 3 || !got["C5"] || !got["C9"] || !got["C13"] {
		t.Fatal(got, err)
	}
	if _, err := ParseOnly("C5,C99"); err == nil {
		t.Fatal("unknown check accepted")
	}
	if got, err := ParseOnly(""); err != nil || got == nil || len(got) != 0 {
		t.Fatal("an empty --only runs nothing:", got, err)
	}
}

func TestPythonIntegerReaders(t *testing.T) {
	for in, want := range map[string]int64{" 10 ": 10, "1_0": 10, "+5": 5, "-3": -3} {
		if n, ok := pyIntText(in); !ok || n != want {
			t.Fatalf("%q: %d %v", in, n, ok)
		}
	}
	for _, in := range []string{"1__0", "_1", "1_", "--5", "", "1.0", "ten", "+-1"} {
		if _, ok := pyIntText(in); ok {
			t.Fatalf("%q read as an integer", in)
		}
	}
	if n, err := pyInt(json.Number("12.7")); err != nil || n != 12 {
		t.Fatal("int() of a float truncates:", n, err)
	}
	if _, err := pyInt(nil); err == nil {
		t.Fatal("int(None) read")
	}
	if _, ok := whole(json.Number("12.0")); ok {
		t.Fatal("a float literal is not a whole number")
	}
	if _, ok := count(json.Number("-1")); ok {
		t.Fatal("a negative counter read")
	}
	if p, err := paramInt(map[string]any{}, "x"); err != nil || p != 0 {
		t.Fatal("an absent param is the proto3 zero")
	}
	if _, err := paramInt(map[string]any{"x": nil}, "x"); err == nil {
		t.Fatal("a null param read as zero")
	}
}

func TestStatusFields(t *testing.T) {
	doc := func(s string) any { v, _ := decode([]byte(s)); return v }
	h, cu := statusFields(doc(`{"sync_info":{"latest_block_height":" 12 ","catching_up":false}}`))
	if h == nil || *h != 12 || cu == nil || *cu {
		t.Fatal(h, cu)
	}
	h, cu = statusFields(doc(`{"sync_info":{"latest_block_height":12.0,"catching_up":"false"}}`))
	if h != nil || cu != nil {
		t.Fatal("a float height or a text flag read:", h, cu)
	}
}

// A check still running at the deadline is unmeasured, and every check after it is not run.
func TestDeadlineStopsACheck(t *testing.T) {
	blocked := func(ctx context.Context, c *Ctx) Result {
		<-ctx.Done()
		time.Sleep(10 * time.Millisecond)
		return Result{ID: "C1", State: OK}
	}
	ran := false
	table := map[string]check{"C1": blocked, "C5": func(context.Context, *Ctx) Result { ran = true; return Result{ID: "C5", State: OK} }}
	opts := Options{Only: map[string]bool{"C1": true, "C5": true}, Deadline: 100 * time.Millisecond}
	r := run(context.Background(), opts, Env{}, time.Now, table)
	if len(r.Checks) != 2 || r.Checks[0].State != Unmeasured || !strings.Contains(r.Checks[0].Measured, "deadline") ||
		r.Checks[1].State != Unmeasured || !strings.HasPrefix(r.Checks[1].Measured, "not run") || ran {
		t.Fatalf("%+v", r.Checks)
	}
	if r.RC != ExitUnmeasured {
		t.Fatal(r.RC)
	}
}

func TestCrashedCheckIsUnmeasured(t *testing.T) {
	table := map[string]check{"C5": func(context.Context, *Ctx) Result { panic(crash{"TypeError: x"}) }}
	r := run(context.Background(), Options{Only: map[string]bool{"C5": true}}, Env{}, time.Now, table)
	if r.Checks[0].State != Unmeasured || !strings.Contains(r.Checks[0].Measured, "TypeError") {
		t.Fatalf("%+v", r.Checks)
	}
}

func TestSkippedChecks(t *testing.T) {
	r := run(context.Background(), Options{Only: map[string]bool{"C6": true, "C7": true, "C10": true, "C11": true, "C12": true},
		Quick: true}, Env{}, time.Now, checks)
	if len(r.Checks) != 0 || len(r.Skipped) != 5 || r.RC != ExitUnmeasured {
		t.Fatalf("%+v %+v", r.Checks, r.Skipped)
	}
}

func TestRetarget(t *testing.T) {
	r := &Report{Checks: []Result{{Fix: SLOT0Compose + "restart miner" + slot0NewIDFix}}}
	r.Retarget("bash slots.sh run 2  ")
	if r.Checks[0].Fix != "bash slots.sh run 2 restart miner"+slotKKeyFix {
		t.Fatal(r.Checks[0].Fix)
	}
}

// Until F26 publishes its references, C13 is skipped with its reason: checks that are ok, and C13, exit 0.
func TestC13BlocksNothing(t *testing.T) {
	ok := func(id string) check {
		return func(context.Context, *Ctx) Result { return result(id, Names[id], OK, "", "", "") }
	}
	table := map[string]check{"C1": ok("C1"), "C5": ok("C5")}
	r := run(context.Background(), Options{Only: map[string]bool{"C1": true, "C5": true, "C13": true}}, Env{}, time.Now, table)
	if r.RC != ExitOK || len(r.Checks) != 2 || r.Summary["checks"] != 2 || r.Summary[Unmeasured] != 0 {
		t.Fatalf("C13 counted: rc %d, %+v, %+v", r.RC, r.Checks, r.Summary)
	}
	if len(r.Skipped) != 1 || r.Skipped[0].ID != "C13" || r.Skipped[0].Why != c13Unpublished {
		t.Fatalf("C13 not said: %+v", r.Skipped)
	}
	alone := run(context.Background(), Options{Only: map[string]bool{"C13": true}}, Env{}, time.Now, checks)
	if alone.RC != ExitUnmeasured || len(alone.Checks) != 0 || len(alone.Skipped) != 1 {
		t.Fatalf("a run of C13 alone checked something: %+v", alone)
	}
}

func TestMaxAgeS(t *testing.T) {
	if b, err := MaxAgeS(Env{}); err != nil || b != 1200 {
		t.Fatal(b, err)
	}
	if b, err := MaxAgeS(Env{"OLLAMA_TIMEOUT": "3000"}); err != nil || b != 6000 {
		t.Fatal(b, err)
	}
	if _, err := MaxAgeS(Env{"OLLAMA_TIMEOUT": "slow"}); err == nil {
		t.Fatal("a timeout that is not an integer read")
	}
}

func TestRegistryURL(t *testing.T) {
	for env, want := range map[string]string{
		"https://registry.example/capacity":     "https://registry.example/capacity",
		"https://127.0.0.1/capacity":            "",
		"http://registry.example/capacity":      "",
		` "https://registry.example/x" `:        "https://registry.example/x",
		"https://registry.example:443/capacity": "https://registry.example:443/capacity",
	} {
		if got, _ := registryURL(Env{"DENDRA_CAPACITY_URL": env}); got != want {
			t.Fatalf("%q: %q, want %q", env, got, want)
		}
	}
	if got, _ := registryURL(Env{"DENDRA_NODE": "tcp://chain.example:26657"}); got != "https://chain.example/capacity" {
		t.Fatal(got)
	}
	if got, _ := registryURL(Env{"DENDRA_NODE": "tcp://chain:26657"}); got != "" {
		t.Fatal("a container alias read as a public registry:", got)
	}
}

func writeDoc(t *testing.T, beat time.Time, tasks []string, judge map[string]any) string {
	t.Helper()
	return writeDocAt(t, time.Now(), beat, tasks, judge)
}

func writeDocAt(t *testing.T, written, beat time.Time, tasks []string, judge map[string]any) string {
	t.Helper()
	b := status.NewBoard()
	for k, v := range judge {
		if err := b.SetField("judge", k, v); err != nil {
			t.Fatal(err)
		}
	}
	var states []supervise.State
	for _, n := range tasks {
		states = append(states, supervise.State{Name: n, Core: n == "daemon", Running: true, BeatAt: beat})
	}
	d, _ := b.Document(states, written)
	path := filepath.Join(t.TempDir(), "status.json")
	if err := status.Write(path, d); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestC9ReadsTheTasks(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		tasks []string
		age   time.Duration
		env   Env
		want  string
	}{
		{[]string{"daemon", "reveal", "capacity"}, 10 * time.Second, Env{}, OK},
		{[]string{"daemon", "reveal"}, 10 * time.Second, Env{}, KO},
		{[]string{"reveal", "capacity"}, 10 * time.Second, Env{}, KO},
		{[]string{"daemon", "capacity"}, 10 * time.Second, Env{}, KO},
		{[]string{"daemon", "capacity"}, 10 * time.Second, Env{"DENDRA_MINER_REVEAL": "0"}, OK},
		{[]string{"daemon", "reveal", "capacity"}, 10 * time.Second, Env{"DENDRA_MINER_JUDGE": "1"}, KO},
		{[]string{"daemon", "reveal", "capacity"}, 5000 * time.Second, Env{}, KO},
	} {
		c9 := newCtx(Options{StatusPath: writeDoc(t, now.Add(-c.age), c.tasks, nil)}, c.env, time.Now)
		if got := c9Processes(context.Background(), c9); got.State != c.want {
			t.Fatalf("%v %v %v: %+v", c.tasks, c.age, c.env, got)
		}
	}
	absent := newCtx(Options{StatusPath: filepath.Join(t.TempDir(), "none.json")}, Env{}, time.Now)
	if got := c9Processes(context.Background(), absent); got.State != Unmeasured {
		t.Fatalf("%+v", got)
	}
}

// A state document outlives the process that wrote it: one older than status.MaxAge, or as far in the
// future, is not read, whatever its tasks say; one within the bound is.
func TestC9RefusesAnOldDocument(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		written time.Duration
		want    string
	}{{-1000 * time.Second, Unmeasured}, {1000 * time.Second, Unmeasured}, {-status.MaxAge - time.Second, Unmeasured},
		{-60 * time.Second, OK}, {30 * time.Second, OK}} {
		path := writeDocAt(t, now.Add(c.written), now.Add(-10*time.Second), []string{"daemon", "reveal", "capacity"}, nil)
		got := c9Processes(context.Background(), newCtx(Options{StatusPath: path}, Env{}, time.Now))
		if got.State != c.want || (c.want == Unmeasured && !strings.Contains(got.Reason, "not a reading of now")) {
			t.Fatalf("a document written %v from now: %+v", c.written, got)
		}
	}
}

// json.loads reads NaN, Infinity and -Infinity, and so does decode; each is a number no integer reader takes.
func TestDecodeReadsAsJSONLoads(t *testing.T) {
	v, err := decode([]byte(` {"a": NaN, "b": [-Infinity,Infinity ], "NaN": "NaN", "c": 0.000000000001e-1}`))
	d, _ := v.(map[string]any)
	b, _ := d["b"].([]any)
	if err != nil || d["a"] != json.Number("NaN") || len(b) != 2 || b[0] != json.Number("-Infinity") ||
		b[1] != json.Number("Infinity") || d["NaN"] != "NaN" || d["c"] != json.Number("0.000000000001e-1") {
		t.Fatal(v, err)
	}
	for _, bad := range []string{`-NaN`, `NaN5`, `[1 NaN]`, `NaNa`, `{"a": Infinityy}`, `nan`, `- Infinity`, `"x" NaN`} {
		if _, err := decode([]byte(bad)); err == nil {
			t.Fatalf("%s read", bad)
		}
	}
	if _, ok := whole(json.Number("NaN")); ok {
		t.Fatal("NaN read as a whole number")
	}
	if _, err := pyInt(json.Number("Infinity")); err == nil {
		t.Fatal("int(inf) read")
	}
	if h, _ := statusFields(d); h != nil {
		t.Fatal(h)
	}
	if h, _ := statusFields(map[string]any{"sync_info": map[string]any{"latest_block_height": json.Number("NaN")}}); h != nil {
		t.Fatal("a NaN height read:", *h)
	}
	bom := []byte("\xef\xbb\xbf{\"req\": []}")
	if _, err := decode(bom); err == nil {
		t.Fatal("a byte order mark read in a str")
	}
	if v, err := decodeBody(bom); err != nil || v == nil {
		t.Fatal("a byte order mark refused in bytes:", err)
	}
	bad := []byte("{\"a\": \"\xff\"}")
	if _, err := decodeText(bad); err == nil {
		t.Fatal("a file that is not UTF-8 read")
	}
	if _, err := decodeBody(bad); err == nil {
		t.Fatal("a body that is not UTF-8 read")
	}
	if _, err := decode(bad); err != nil {
		t.Fatal("decode with replace refused:", err)
	}
}

// A transaction, a tx, a body, messages or a message that is not of its shape fail the reading; an empty one
// is the Python's `or {}` and reads as nothing.
func TestMessagesShape(t *testing.T) {
	obj := func(s string) map[string]any { v, _ := decode([]byte(s)); return v.(map[string]any) }
	for _, s := range []string{`{"tx": "abc"}`, `{"tx": {"body": [1]}}`, `{"tx": {"body": {"messages": "x"}}}`,
		`{"tx": {"body": {"messages": {"a": 1}}}}`, `{"tx": {"body": {"messages": ["x"]}}}`, `{"tx": {"body": {"messages": [{}, null]}}}`} {
		if _, err := messages(obj(s)); err == nil {
			t.Fatalf("%s read", s)
		}
	}
	for _, s := range []string{`{}`, `{"tx": ""}`, `{"tx": {}}`, `{"tx": {"body": 0}}`, `{"tx": {"body": {"messages": []}}}`} {
		if m, err := messages(obj(s)); err != nil || len(m) != 0 {
			t.Fatalf("%s: %v %v", s, m, err)
		}
	}
	if m, err := messages(obj(`{"tx": {"body": {"messages": [{"@type": "x"}]}}}`)); err != nil || len(m) != 1 {
		t.Fatal(m, err)
	}
}

// (opts.node_id or env).strip(): a --node-id of spaces does not fall back to DENDRA_SIGN_KEY.
func TestC8NodeIDOfSpaces(t *testing.T) {
	c := newCtx(Options{NodeID: " \t", CapacityURL: "https://registry.example/capacity"}, Env{"DENDRA_SIGN_KEY": "dm1x"}, time.Now)
	if got := c8Capacity(context.Background(), c); got.State != Unmeasured || !strings.Contains(got.Measured, "no node name") {
		t.Fatalf("%+v", got)
	}
}

func TestC8ReportsRegistry404AsNetworkAvailability(t *testing.T) {
	now := time.Unix(1000, 0)
	path := filepath.Join(t.TempDir(), "capacity.json")
	if err := os.WriteFile(path, []byte(`{"outcome":"refused","at":1000,"http_code":404,"why":"old status text"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newCtx(Options{NodeID: "dm1x", PrivateCapacity: true}, Env{
		"DENDRA_CAPACITY_URL": "https://registry.example/capacity",
		capacityStatusEnv:     path,
	}, func() time.Time { return now })
	got := c8Capacity(context.Background(), c)
	if got.State != Unmeasured || got.Measured != "the network's capacity registry was unavailable at the last attempt (HTTP 404)" ||
		got.Reason != "the capacity report is informational and does not affect mainnet pay" || got.Fix != "" {
		t.Fatalf("capacity self-test = %+v", got)
	}
}

func TestC12ReadsTheJudgeBlock(t *testing.T) {
	now := time.Now()
	jm := map[string]any{"at": now.Unix() - 5, "gate": "open", "unloads": 0, "oom_seen": 0}
	base := filepath.Join(t.TempDir(), "baseline.json")
	env := Env{"DENDRA_MINER_JUDGE": "1", BaselineEnv: base}
	c := newCtx(Options{StatusPath: writeDoc(t, now, []string{"daemon"}, map[string]any{JudgeMemoryKey: jm})}, env, time.Now)
	if got := c12JudgeMemory(context.Background(), c); got.State != OK {
		t.Fatalf("%+v", got)
	}
	if b, err := os.ReadFile(base); err != nil || !bytes.Contains(b, []byte(`"unloads":0`)) {
		t.Fatal("the baseline was not kept:", string(b), err)
	}
	jm["unloads"] = 2
	c = newCtx(Options{StatusPath: writeDoc(t, now, []string{"daemon"}, map[string]any{JudgeMemoryKey: jm})}, env, time.Now)
	if got := c12JudgeMemory(context.Background(), c); got.State != KO {
		t.Fatalf("an emergency unload since the last run is not a fault: %+v", got)
	}
	jm["at"] = now.Unix() - 5000
	c = newCtx(Options{StatusPath: writeDoc(t, now, []string{"daemon"}, map[string]any{JudgeMemoryKey: jm})}, env, time.Now)
	if got := c12JudgeMemory(context.Background(), c); got.State != Unmeasured {
		t.Fatalf("an old reading read: %+v", got)
	}
}

func TestNorm(t *testing.T) {
	for in, want := range map[string]string{"bench": "bench:latest", " bench:q4 ": "bench:q4", "lib/bench": "lib/bench:latest",
		"host:5000/bench": "host:5000/bench:latest", "": ""} {
		if got := Norm(in); got != want {
			t.Fatalf("%q: %q", in, got)
		}
	}
}

func TestGuardWaitFromEnv(t *testing.T) {
	for in, want := range map[string]time.Duration{"": GuardWait, "6": 6 * time.Second, "1_0": 10 * time.Second,
		" 1e1 ": 10 * time.Second, "-1": GuardWait, "nan": GuardWait, "inf": GuardWait, "soon": GuardWait, "0": 0,
		"9e9": 9e9 * time.Second, "1e10": MaxDuration, "1e300": MaxDuration} {
		if got := GuardWaitFromEnv(Env{"DENDRA_SERVE_GUARD_WAIT_S": in}); got != want {
			t.Fatalf("%q: %v", in, got)
		}
	}
}

func TestGuardThreeAnswers(t *testing.T) {
	measured := 0
	at := func(size, vram int64) Measure {
		return func(string, string, time.Duration) (*big.Int, *big.Int, string) {
			measured++
			return big.NewInt(size), big.NewInt(vram), ""
		}
	}
	unread := func(string, string, time.Duration) (*big.Int, *big.Int, string) { return nil, nil, "no answer" }
	var out bytes.Buffer
	g := Guard{Backend: "ollama", Endpoint: "http://e", Model: "bench"}
	if g.Decide(&out, at(100, 100)) != GuardOK || g.Decide(&out, at(100, 40)) != GuardOK {
		t.Fatal("a model on a GPU refused")
	}
	if g.Decide(&out, at(100, 0)) != GuardRefused {
		t.Fatal("a model on the CPU passed")
	}
	if g.Decide(&out, unread) != GuardUnmeasured {
		t.Fatal("an unread placement passed")
	}
	judge := g
	judge.JudgeOn, judge.JudgeModel = true, "bench:latest"
	measured = 0
	if judge.Decide(&out, at(100, 0)) != GuardOK || measured != 0 {
		t.Fatal("the judge role on the CPU was measured or refused")
	}
	empty := g
	empty.Model = ""
	if empty.Decide(&out, at(1, 1)) != GuardUnmeasured {
		t.Fatal("an empty model passed")
	}
	mock := g
	mock.Backend = "mock"
	if mock.Decide(&out, unread) != GuardOK {
		t.Fatal("another backend is not this guard's")
	}
}

func TestPlacementReadsPS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			w.Write([]byte(`{"models":[{"name":"x:latest","size":5},{"model":"bench:latest","size":100}]}`))
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	size, vram, why := Placement(srv.URL+"/", "bench", 0)
	if size == nil || size.Int64() != 100 || vram.Sign() != 0 {
		t.Fatal("an omitted size_vram is the CPU:", size, vram, why)
	}
}

func TestLockOneAtATime(t *testing.T) {
	dir := t.TempDir()
	state, release := OneAtATime(Env{}, dir)
	if state != Held && state != Unguarded {
		t.Fatal(state)
	}
	defer release()
	if state == Held {
		if again, r2 := OneAtATime(Env{}, dir); again != Busy {
			r2()
			t.Fatal("a second self-test ran beside the first")
		}
	}
}
