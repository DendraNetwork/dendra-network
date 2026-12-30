package judgeseat

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

// help answers the help of every verb as offered, and runs answer for the other calls.
func runner(answer func(args []string) presence.Answer) Runner {
	return func(args ...string) presence.Answer {
		if len(args) > 0 && args[len(args)-1] == "--help" {
			return presence.Answer{Out: "Usage:\n  dendrad " + strings.Join(args[:len(args)-1], " ") + " [flags]\n", Ran: true}
		}
		return answer(args)
	}
}

func TestReadDeclaration(t *testing.T) {
	for _, c := range []struct {
		name, out  string
		code       int
		state, why string
		fields     *Fields
	}{
		{"empty is not declared", "{}", 0, NotDeclared, "", &Fields{}},
		{"declared", `{"declared": true, "declared_height": "12", "missed_draws": "2"}`, 0, Declared, "", &Fields{Declared: true, DeclaredHeight: 12, MissedDraws: 2}},
		{"an unknown field is unknown", `{"declared": false, "zeta": 1, "alpha": 2}`, 0, ReadUnknown, "the answer carries fields this daemon does not read (alpha, zeta)", nil},
		{"declared not a boolean", `{"declared": "yes"}`, 0, ReadUnknown, "`declared` is not a boolean", nil},
		{"a null height", `{"declared": true, "declared_height": null}`, 0, ReadUnknown, "`declared_height` is not an integer", nil},
		{"a negative count", `{"missed_draws": -1}`, 0, ReadUnknown, "`missed_draws` is not an integer", nil},
		{"not an object", `[1]`, 0, ReadUnknown, "the answer of `dendrad query jobs miner-judge` is not a JSON object", nil},
		{"a failed read", "", 1, ReadUnknown, "`dendrad query jobs miner-judge` failed (exit 1)", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			var seen []string
			run := runner(func(args []string) presence.Answer {
				seen = args
				return presence.Answer{Out: c.out, Code: c.code, Ran: true}
			})
			state, f, why := ReadDeclaration(run, &presence.KitCLI{Run: run}, []string{"--node", "n"}, "dm1x")
			if state != c.state || why != c.why {
				t.Fatalf("got %q %q", state, why)
			}
			if (f == nil) != (c.fields == nil) || (f != nil && *f != *c.fields) {
				t.Fatalf("fields %+v", f)
			}
			if strings.Join(seen, " ") != "query jobs miner-judge --output json --node n -- dm1x" {
				t.Fatalf("argv %v", seen)
			}
		})
	}
	parent := func(args ...string) presence.Answer {
		return presence.Answer{Out: "Usage:\n  dendrad query jobs [command]\n", Ran: true}
	}
	if state, _, _ := ReadDeclaration(parent, &presence.KitCLI{Run: parent}, nil, "dm1x"); state != ReadUnsupported {
		t.Fatalf("a dendrad without the verb read %q", state)
	}
}

func TestActionAndReturn(t *testing.T) {
	a := presence.EpochApplied
	for _, c := range []struct {
		acting                     string
		role, draining, registered bool
		state, want                string
	}{
		{a, true, false, true, NotDeclared, "true"},
		{a, true, false, true, Declared, ""},
		{a, false, false, true, Declared, "false"},
		{a, true, true, true, Declared, "false"},
		{a, false, false, true, NotDeclared, ""},
		{a, true, false, false, NotDeclared, ""},
		{presence.EpochNotApplied, true, false, true, NotDeclared, ""},
		{a, true, false, true, ReadUnknown, ""},
	} {
		if got := Action(c.acting, c.role, c.draining, c.registered, c.state); got != c.want {
			t.Fatalf("%+v: %q", c, got)
		}
	}
	if ReturnAction(a, true, false, true, Declared, ExcludedMissed, ReadyYes, false) != "true" {
		t.Fatal("an excluded judge that can answer is not sent back")
	}
	for _, r := range []Ready{ReadyNo, ReadyUnknown} {
		if ReturnAction(a, true, false, true, Declared, ExcludedWindow, r, false) != "" {
			t.Fatal("a judge that cannot answer is sent back")
		}
	}
	if ReturnAction(a, true, false, true, Declared, ExcludedMissed, ReadyYes, true) != "" {
		t.Fatal("a held judge is sent back")
	}
	if ReturnAction(a, true, false, true, Declared, ExclusionUnknown, ReadyYes, false) != "" {
		t.Fatal("an unread exclusion sends a declaration")
	}
}

func TestLimitsAndExclusion(t *testing.T) {
	params := func(out string) Runner {
		return func(args ...string) presence.Answer {
			if strings.Join(args, " ") != "query jobs params --output json --" {
				t.Fatalf("argv %v", args)
			}
			return presence.Answer{Out: out, Ran: true}
		}
	}
	for _, c := range []struct {
		out       string
		cap, wind uint64
		why       string
	}{
		{`{"params": {}}`, 3, 51840, ""},
		{`{"params": {"judge_verdict_window_blocks": "0", "juror_freshness_blocks": "150"}}`, 3, 150, ""},
		{`{"params": {"judge_missed_draws_max": "5", "judge_verdict_window_blocks": "40", "juror_freshness_blocks": "150"}}`, 5, 40, ""},
		{`{"params": {"judge_missed_draws_max": "-2"}}`, 0, 0, "`judge_missed_draws_max` is not an integer"},
		{`not JSON`, 0, 0, "the answer of `dendrad query jobs params` is not its response"},
	} {
		l, why := ReadLimits(params(c.out), nil)
		if why != c.why || (l == nil) != (c.why != "") || (l != nil && (l.MissedDrawsMax != c.cap || l.WindowBlocks != c.wind)) {
			t.Fatalf("%s: %+v %q", c.out, l, why)
		}
	}
	h := func(v int64) *int64 { return &v }
	l := &Limits{MissedDrawsMax: 3, WindowBlocks: 100}
	for _, c := range []struct {
		f    *Fields
		l    *Limits
		h    *int64
		want string
	}{
		{&Fields{MissedDraws: 3, LastVerdictHeight: 990}, l, h(1000), ExcludedMissed},
		{&Fields{DeclaredHeight: 100, LastVerdictHeight: 200}, l, h(1000), ExcludedWindow},
		{&Fields{DeclaredHeight: 100, LastVerdictHeight: 900}, l, h(1000), ExclusionNone},
		{&Fields{DeclaredHeight: 2000}, l, h(1000), ExclusionNone},
		{nil, l, h(1000), ExclusionUnknown},
		{&Fields{}, nil, h(1000), ExclusionUnknown},
		{&Fields{}, l, nil, ExclusionUnknown},
		{&Fields{}, l, h(0), ExclusionUnknown},
	} {
		if got, _ := Exclusion(c.f, c.l, c.h); got != c.want {
			t.Fatalf("%+v: %q", c.f, got)
		}
	}
}

func TestChainHeight(t *testing.T) {
	for out, want := range map[string]int64{
		`{"sync_info": {"latest_block_height": "42"}}`:              42,
		`{"sync_info": {}, "SyncInfo": {"latest_block_height": 7}}`: 7,
	} {
		run := func(args ...string) presence.Answer { return presence.Answer{Out: out, Ran: true} }
		if got := ChainHeight(run, nil); got == nil || *got != want {
			t.Fatalf("%s: %v", out, got)
		}
	}
	for _, out := range []string{`{"sync_info": {"latest_block_height": "-3"}}`, `{"sync_info": {"latest_block_height": "x"}}`, `{}`, `[]`} {
		run := func(args ...string) presence.Answer { return presence.Answer{Out: out, Ran: true} }
		if got := ChainHeight(run, nil); got != nil {
			t.Fatalf("%s read %d", out, *got)
		}
	}
}

func TestMemoryChannel(t *testing.T) {
	var none *Memory
	if none.Decision() != nil {
		t.Fatal("a nil channel holds a decision")
	}
	m := &Memory{}
	if m.Decision() != nil {
		t.Fatal("an empty channel holds a decision")
	}
	if err := m.Publish(map[string]any{"at": int64(5), "mode": "resident", "footprint_mb": int64(18167)}); err != nil {
		t.Fatal(err)
	}
	d := m.Decision()
	if d["mode"] != "resident" || d["at"] == nil || d["footprint_mb"].(interface{ String() string }).String() != "18167" {
		t.Fatalf("decision %v", d)
	}
}

func TestDrainChannel(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	d := &Drain{ID: "dm1x", Dir: dir, Log: func(s string) { lines = append(lines, s) }}
	if d.Start() || len(lines) != 0 {
		t.Fatal("a drain invented at start")
	}
	if d.Check() {
		t.Fatal("a change invented")
	}
	if err := os.Symlink("absent", filepath.Join(dir, "drain")); err != nil {
		t.Fatal(err)
	}
	if !d.Check() || !d.Draining() || d.Check() {
		t.Fatal("a dangling drain link is the signal, said once")
	}
	if err := os.Remove(filepath.Join(dir, "drain")); err != nil {
		t.Fatal(err)
	}
	if !d.Check() || d.Draining() || len(lines) != 2 || !strings.Contains(lines[1], "no longer draining") {
		t.Fatalf("lines %q", lines)
	}
}

func TestParseDurationAndSettings(t *testing.T) {
	for in, want := range map[string]float64{"600": 600, "1h30m": 5400, "10m": 600, "1.5s": 1.5, "250ms": 0.25, "+2m": 120} {
		if got, ok := ParseDuration(in); !ok || got != want {
			t.Fatalf("%s: %v %v", in, got, ok)
		}
	}
	if got, ok := ParseDuration("-1"); !ok || got <= 1e300 {
		t.Fatal("a negative keep-alive is infinite")
	}
	for _, in := range []string{"", "soon", "1x", "nan", "inf", "0x10"} {
		if _, ok := ParseDuration(in); ok {
			t.Fatalf("%q read as a duration", in)
		}
	}
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	s, err := ReadSettings(env(nil))
	if err != nil || s.PeriodS != 5 || s.PSISomePct != 10 || s.PromoteAfterS != 3600 || s.OndemandKeepalive != "600s" || s.MemLimitMB != nil {
		t.Fatalf("defaults %+v %v", s, err)
	}
	_, err = ReadSettings(env(map[string]string{"DENDRA_MEMWATCH_PERIOD_S": "1", "DENDRA_MEMWATCH_PSI_SOME_PCT": "101",
		"DENDRA_JUDGE_MEM_LIMIT_MB": "0", "DENDRA_JUDGE_MODE": "always"}))
	if err == nil {
		t.Fatal("invalid memory settings accepted")
	}
	for _, name := range []string{"DENDRA_MEMWATCH_PERIOD_S", "DENDRA_MEMWATCH_PSI_SOME_PCT", "DENDRA_JUDGE_MEMORY", "DENDRA_JUDGE_MODE"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("%s missing from %v", name, err)
		}
	}
}

func TestGateAndUnloadReasons(t *testing.T) {
	v := func(n int64) *int64 { return &n }
	f := func(x float64) *float64 { return &x }
	r := Readings{MemAvailable: v(8192), ActiveFile: v(1024)}
	if g, why := Gate(r, v(2049), 0, nil, v(1024), nil, 1000, "file+kv"); g != "open" || why != "7168 MiB free beside the warm cache, the model needs 2049 MiB" {
		t.Fatalf("%s %s", g, why)
	}
	if g, _ := Gate(r, v(2048), 0, nil, v(1024), nil, 1000, "file"); g != "closed" {
		t.Fatal("a lower bound opened the gate")
	}
	if g, why := Gate(r, v(2049), 0, nil, v(1024), f(1061.5), 1000, "file+kv"); g != "closed" || why != "paused after a memory shortage until 1061 (61 s)" {
		t.Fatalf("%s %s", g, why)
	}
	if g, _ := Gate(Readings{MemAvailable: v(8192), PSIFull10: f(0.5)}, v(1), 0, nil, v(1), nil, 1000, "file+kv"); g != "closed" {
		t.Fatal("a stall let a load through")
	}
	got := UnloadReasons(Readings{MemAvailable: v(1000), PSISome10: f(12.5)}, v(40), v(1024), v(2049), 10, true, 0)
	if len(got) != 3 || got[1] != "memory pressure (some avg10 12.5 >= 10)" {
		t.Fatalf("reasons %q", got)
	}
	if got := UnloadReasons(Readings{PSIFull10: f(9)}, nil, nil, nil, 10, true, 0); len(got) != 0 {
		t.Fatalf("a stall alone unloads: %q", got)
	}
}

func TestKVCacheMB(t *testing.T) {
	ctx, par := int64(4096), int64(1)
	info := map[string]any{"general.architecture": "a", "a.block_count": int64(48), "a.attention.head_count_kv": int64(4),
		"a.attention.key_length": int64(128), "a.attention.value_length": int64(128)}
	if got := KVCacheMB(info, &ctx, &par); got == nil || *got != 384 {
		t.Fatalf("kv %v", got)
	}
	odd := map[string]any{"general.architecture": "a", "a.block_count": int64(1), "a.attention.head_count_kv": int64(1),
		"a.attention.key_length": int64(1), "a.attention.value_length": int64(1)}
	if got := KVCacheMB(odd, &ctx, &par); got == nil || *got != 1 {
		t.Fatal("the cache is rounded up to a whole MiB")
	}
	if got := DeclaredFootprint("qwen3:30b-a3b-instruct-2507-q4_K_M", &ctx, &par, nil); got == nil || *got != 17697+384 {
		t.Fatalf("declared %v", got)
	}
	other := int64(17000)
	if DeclaredFootprint("qwen3:30b-a3b-instruct-2507-q4_K_M", &ctx, &par, &other) != nil {
		t.Fatal("a declared line describes another file")
	}
}

func engineServer(t *testing.T, tags func() string) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(tags()))
	}))
	t.Cleanup(s.Close)
	return s
}

func TestWaitModel(t *testing.T) {
	probes := 0
	s := engineServer(t, func() string {
		probes++
		if probes < 4 {
			return `{"models": [{"name": "other:latest"}]}`
		}
		return `{"models": [{"name": "judge:q4"}]}`
	})
	var lines []string
	o := WaitModel(s.URL, "judge:q4", "dm1x", func() bool { return true }, func(time.Duration) {}, func(l string) { lines = append(lines, l) })
	if !o.Found || !o.Live || o.Waited != 30 || len(lines) != 3 || !strings.HasSuffix(lines[0], "0s elapsed") {
		t.Fatalf("%+v %q", o, lines)
	}
	alive := 3
	o = WaitModel(s.URL, "absent:q4", "dm1x", func() bool { alive--; return alive > 0 }, func(time.Duration) {}, func(string) {})
	if o.Found || o.Live || o.Waited != 20 {
		t.Fatalf("a daemon that stops ends the wait: %+v", o)
	}
	lines = nil
	o = WaitModel(s.URL, "absent:q4", "dm1x", func() bool { return true }, func(time.Duration) {}, func(l string) { lines = append(lines, l) })
	if o.Found || !o.Live || o.Waited != WaitBound {
		t.Fatalf("the wait is bounded: %+v", o)
	}
	// A judge without its model still answers its sealed seats, so no line calls them mute.
	said := strings.Join(lines, "\n")
	if strings.Contains(said, "mute") || strings.Count(said, "sealed seats") != 2 {
		t.Fatalf("the lines on a missing model: %s", said)
	}
}

func TestGatedProbe(t *testing.T) {
	ran := 0
	probe := func() presence.Reading { ran++; return presence.Reading{State: presence.Answered} }
	if r := Gated(probe, func() (bool, string) { return false, "no room" })(); r.State != presence.Unmeasured || r.Why != "held by the memory guard: no room" || ran != 0 {
		t.Fatalf("a held probe ran or read %+v", r)
	}
	if r := Gated(probe, func() (bool, string) { return true, "" })(); r.State != presence.Answered || ran != 1 {
		t.Fatal("an open gate held the probe")
	}
	if r := Gated(probe, nil)(); r.State != presence.Answered || ran != 2 {
		t.Fatal("no gate held the probe")
	}
}

func TestAnswerReadyOrder(t *testing.T) {
	s := engineServer(t, func() string { return `{"models": [{"name": "judge:q4"}]}` })
	open := func() (bool, string) { return true, "room" }
	worker := func() (string, string) { return "judge:q4", "" }
	named := func() string { return "judge:q4" }
	if r, _ := AnswerReady(nil, worker, named, s.URL); r != ReadyUnknown {
		t.Fatal("no memory guard is a reading not made")
	}
	if r, why := AnswerReady(open, func() (string, string) { return "", "none runs" }, named, s.URL); r != ReadyUnknown || !strings.HasSuffix(why, "(none runs)") {
		t.Fatalf("%v %s", r, why)
	}
	if r, _ := AnswerReady(open, worker, func() string { return "" }, s.URL); r != ReadyUnknown {
		t.Fatal("a guard about another model answered")
	}
	if r, _ := AnswerReady(func() (bool, string) { return false, "no room" }, worker, named, s.URL); r != ReadyNo {
		t.Fatal("a closed guard let the judge answer")
	}
	if r, _ := AnswerReady(open, func() (string, string) { return "absent:q4", "" }, func() string { return "absent:q4" }, s.URL); r != ReadyNo {
		t.Fatal("an engine without the model let the judge answer")
	}
	if r, why := AnswerReady(open, worker, named, s.URL); r != ReadyYes || !strings.HasSuffix(why, "(room)") {
		t.Fatalf("%v %s", r, why)
	}
}

func TestMemoryReadingsAndLimits(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc/pressure"), 0700); err != nil {
		t.Fatal(err)
	}
	for key, raw := range map[string]string{
		"meminfo":         "MemTotal: 1048577\nMemAvailable: 3071 kB\nMemFree: -1 kB\n",
		"vmstat":          "pswpout 123\n",
		"pressure/memory": "some avg10=1.234567 avg300=NaN\nfull avg10=0x1p0\n",
	} {
		if err := os.WriteFile(filepath.Join(root, "proc", key), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := ReadReadings(root, 1)
	if r.MemTotal == nil || *r.MemTotal != 1 || r.MemAvailable == nil || *r.MemAvailable != 2 || r.MemFree != nil ||
		r.Pswpout == nil || *r.Pswpout != 123 || r.PSISome10 == nil || *r.PSISome10 != 1.234567 || r.PSISome300 != nil || r.PSIFull10 != nil {
		t.Fatalf("unexpected memory readings %+v", r)
	}
	for _, s := range []string{"1e999", "--2", "0x1p1", "2us", "NaN"} {
		if _, ok := ParseDuration(s); ok {
			t.Errorf("accepted keep-alive %q", s)
		}
	}
	env := map[string]string{"DENDRA_JUDGE_HEADROOM_MB": "9007199254740993"}
	settings, err := ReadSettings(func(name string) string { return env[name] })
	if err != nil || settings.HeadroomMB != 9007199254740993 {
		t.Error(settings.HeadroomMB, err)
	}
}
