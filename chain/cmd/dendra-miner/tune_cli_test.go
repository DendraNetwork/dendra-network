package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/tune"
)

var tuneNow = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// tuneEngine is the bench's engine behind the verb: 8 threads answer twice as fast, and 12 threads answer faster still
// but differently (the case the quality guard exists for).
type tuneEngine struct {
	peak  uint64
	clock *time.Time // when set, every run takes 20 seconds of the rig's clock
}

func (e tuneEngine) Run(s tune.Settings, prompt string) (tune.Sample, error) {
	if e.clock != nil {
		*e.clock = e.clock.Add(20 * time.Second)
	}
	rate := 10.0
	if s.NumThread == 8 {
		rate = 20
	}
	out := "answer to " + prompt
	if s.NumThread == 12 {
		out += "!"
		rate = 100 // the fastest, and wrong: it must not be kept
	}
	return tune.Sample{Output: out, Tokens: 100, Words: 60, Duration: time.Duration(100 / rate * float64(time.Second)), PeakMB: e.peak}, nil
}

type tuneRig struct {
	t       *testing.T
	dir     string
	version string
	engine  tuneEngine
	smi     hw.Run
	env     map[string]string
	speed   float64
	clock   time.Time
	runs    int // calls of the card reader
}

func newTuneRig(t *testing.T) *tuneRig {
	return &tuneRig{t: t, clock: tuneNow, dir: filepath.Join(t.TempDir(), "tuning"), version: "0.34.4", engine: tuneEngine{peak: 9000},
		smi: fakeSMI(24564, 300), env: map[string]string{"OLLAMA_MODEL": "text-24gb", "OLLAMA_CONTEXT_LENGTH": "4096"}}
}

func (r *tuneRig) deps() (tuneDeps, *bytes.Buffer, *bytes.Buffer) {
	var out, errb bytes.Buffer
	env := map[string]string{"DENDRA_TUNING_DIR": r.dir}
	for k, v := range r.env {
		env[k] = v
	}
	return tuneDeps{
		run: func(argv []string, d time.Duration) (int, string, string, error) { r.runs++; return r.smi(argv, d) },
		do: func(method, url string, body []byte, _ map[string]string, _ time.Duration) ([]byte, int, error) {
			if strings.HasSuffix(url, "/api/version") && r.version != "" {
				return []byte(`{"version":"` + r.version + `"}`), 200, nil
			}
			return nil, 0, os.ErrNotExist
		},
		runner: func(string, string, int) tune.Runner { return r.engine },
		env:    env, cores: 16, ramMB: func() (uint64, bool) { return 64000, true },
		now:    func() time.Time { return r.clock },
		speeds: func(string, time.Time) float64 { return r.speed },
		root:   r.t.TempDir(), stdout: &out, stderr: &errb,
	}, &out, &errb
}

func (r *tuneRig) run(args ...string) (int, string, string) {
	d, out, errb := r.deps()
	rc := tuneMain(d, args)
	return rc, out.String(), errb.String()
}

func TestTuneMeasureStoresTheBestSettingAndStatusAppliesIt(t *testing.T) {
	r := newTuneRig(t)
	if rc, out, _ := r.run(); rc != exitFailed || !strings.Contains(out, "no profile") {
		t.Fatalf("before a measurement: rc %d %q", rc, out)
	}
	rc, out, stderr := r.run("--measure", "--json")
	if rc != exitStopped || !strings.HasPrefix(stderr, "measuring ") || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("rc %d %q %q", rc, out, stderr)
	}
	var got struct {
		Settings  tune.Settings `json:"settings"`
		Gain      float64       `json:"gain_percent"`
		Peak      uint64        `json:"peak_mb"`
		Ceiling   uint64        `json:"ceiling_mb"`
		Baseline  float64       `json:"baseline_tokens_per_s"`
		Tuned     float64       `json:"tuned_tokens_per_s"`
		NumTrials int           `json:"trials"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// 8 threads are twice as fast; 12 are faster still and answer differently: refused.
	if got.Settings.NumThread != 8 || got.Baseline != 10 || got.Tuned != 20 || got.Gain < 99 || got.Gain > 101 {
		t.Fatalf("%+v", got)
	}
	// The ceiling is the memory the card offered before the load: 24564 MB less the 300 in use.
	if got.Ceiling != 24264 || got.Peak != 9000 {
		t.Fatalf("%+v", got)
	}
	rc, out, _ = r.run()
	if rc != exitStopped || !strings.Contains(out, "applied: num_thread=8") {
		t.Fatalf("status after a measurement: rc %d %q", rc, out)
	}
}

func TestTuneTextOutputNamesEveryTrial(t *testing.T) {
	r := newTuneRig(t)
	rc, out, _ := r.run("--measure")
	if rc != exitStopped || !strings.Contains(out, "num_thread=8") || !strings.Contains(out, "quality") || !strings.Contains(out, "engine defaults") || !strings.Contains(out, "stored") {
		t.Fatalf("rc %d %q", rc, out)
	}
}

func TestTuneStatusSaysWhenTheProfileIsNoLongerTheMachinesOwn(t *testing.T) {
	r := newTuneRig(t)
	if rc, _, _ := r.run("--measure"); rc != exitStopped {
		t.Fatal("measure")
	}
	// The engine moved on: the profile is not applied, and the reason is reported.
	r.version = "0.35.0"
	if rc, out, _ := r.run(); rc != exitFailed || !strings.Contains(out, "measure again") {
		t.Fatalf("another engine: rc %d %q", rc, out)
	}
	r.version = "0.34.4"
	// Another card.
	r.smi = fakeSMI(32607, 300)
	if rc, out, _ := r.run(); rc != exitFailed || !strings.Contains(out, "measure again") {
		t.Fatalf("another card: rc %d %q", rc, out)
	}
	r.smi = fakeSMI(24564, 300)
	// Another context.
	if rc, out, _ := r.run("--context", "8192"); rc != exitFailed || !strings.Contains(out, "no profile") && !strings.Contains(out, "measure again") {
		t.Fatalf("another context: rc %d %q", rc, out)
	}
	// Usage: the speed the miner observes fell below three quarters of the measured one (20 tokens a second of 100
	// tokens of 60 words: 12 words a second).
	r.speed = 8.9
	if rc, out, _ := r.run(); rc != exitFailed || !strings.Contains(out, "usage of the machine changed") {
		t.Fatalf("slow: rc %d %q", rc, out)
	}
	r.speed = 9.1
	if rc, out, _ := r.run(); rc != exitStopped || !strings.Contains(out, "applied") {
		t.Fatalf("a speed within a quarter: rc %d %q", rc, out)
	}
}

func TestTuneMeasureOnAFullCardStoresNothing(t *testing.T) {
	r := newTuneRig(t)
	r.engine.peak = 24000 // the engine already holds the card: 10 GB offered, 24 GB loaded
	r.smi = fakeSMI(24564, 14564)
	rc, _, stderr := r.run("--measure")
	if rc != exitFailed || !strings.Contains(stderr, "stop the miner and its engine") || !strings.Contains(stderr, "ceiling") {
		t.Fatalf("rc %d %q", rc, stderr)
	}
	if _, err := os.Stat(r.dir); err == nil {
		entries, _ := os.ReadDir(r.dir)
		if len(entries) != 0 {
			t.Fatalf("a profile was stored: %v", entries)
		}
	}
}

func TestTuneRefusesWhatItCannotDecide(t *testing.T) {
	r := newTuneRig(t)
	delete(r.env, "OLLAMA_MODEL")
	if rc, _, stderr := r.run(); rc != exitRefused || !strings.Contains(stderr, "guesses neither") {
		t.Fatalf("no model: rc %d %q", rc, stderr)
	}
	r = newTuneRig(t)
	delete(r.env, "OLLAMA_CONTEXT_LENGTH")
	if rc, _, _ := r.run("--measure"); rc != exitRefused {
		t.Fatalf("no context: rc %d", rc)
	}
	r = newTuneRig(t)
	for _, args := range [][]string{{"--extra"}, {"stray"}, {"--layers", "x"}, {"--layers", "-1"}, {"--prompts", filepath.Join(t.TempDir(), "missing.json")}} {
		if rc, _, _ := r.run(append([]string{"--measure"}, args...)...); rc != exitRefused {
			t.Errorf("%v: rc %d", args, rc)
		}
	}
	empty := filepath.Join(t.TempDir(), "p.json")
	_ = os.WriteFile(empty, []byte(`[]`), 0o600)
	if rc, _, _ := r.run("--measure", "--prompts", empty); rc != exitRefused {
		t.Errorf("an empty list of prompts: rc %d", rc)
	}
	// The engine does not answer, or the cards cannot be read: not decided, never a default.
	r.version = ""
	if rc, _, stderr := r.run(); rc != exitUnproven || !strings.Contains(stderr, "engine") {
		t.Fatalf("engine down: rc %d %q", rc, stderr)
	}
	r.version = "0.34.4"
	r.env["DENDRA_HW_CARDS"] = "no_toolkit"
	if rc, _, _ := r.run(); rc != exitUnproven {
		t.Fatalf("no toolkit: rc %d", rc)
	}
}

func TestTuneMeasureReadsTheOffloadAxisAndPromptsTheOperatorGives(t *testing.T) {
	r := newTuneRig(t)
	p := filepath.Join(t.TempDir(), "p.json")
	_ = os.WriteFile(p, []byte(`["only prompt"]`), 0o600)
	rc, out, _ := r.run("--measure", "--prompts", p, "--layers", "0, 30")
	if rc != exitStopped || !strings.Contains(out, "num_gpu=0") || !strings.Contains(out, "num_gpu=30") {
		t.Fatalf("rc %d %q", rc, out)
	}
}

// The prompt batch is never measured, kept or announced: no setting of a run names it (engine.Tuning says why).
func TestTuneMeasureNeverTriesThePromptBatch(t *testing.T) {
	r := newTuneRig(t)
	rc, out, stderr := r.run("--measure")
	if rc != exitStopped || strings.Contains(out, "batch") || strings.Contains(stderr, "batch") || !strings.Contains(out, "num_thread=8") {
		t.Fatalf("rc %d %q %q", rc, out, stderr)
	}
	if !strings.Contains(stderr, "measuring 6 prompts (512 tokens an answer at most), 4 settings at most, for 45 minutes at most") {
		t.Fatalf("%q", stderr)
	}
}

func TestTuneMeasureHonoursItsTimeBudgetFlag(t *testing.T) {
	// The flag reaches the search: a run takes 20 seconds of the clock, the baseline is 24 runs (8 minutes), the budget
	// one minute: the baseline is measured, no other setting is, and the note says why.
	r := newTuneRig(t)
	r.engine.clock = &r.clock
	rc, out, _ := r.run("--measure", "--budget", "1")
	if rc != exitStopped || !strings.Contains(out, "note: the time budget was spent") || strings.Contains(out, "num_thread=8") {
		t.Fatalf("rc %d %q", rc, out)
	}
	r = newTuneRig(t)
	for _, v := range []string{"0", "-3", "1441", "x"} {
		if rc, _, stderr := r.run("--measure", "--budget", v); rc != exitRefused {
			t.Errorf("--budget %s: rc %d %q", v, rc, stderr)
		}
	}
	if _, _, stderr := r.run("--measure", "--budget", "7"); !strings.Contains(stderr, "for 7 minutes at most") {
		t.Fatalf("%q", stderr)
	}
}

func TestKitDoesNotInstallAManualProfile(t *testing.T) {
	defer enginepkg.SetTuning(nil)
	r := newTuneRig(t)
	if rc, _, _ := r.run("--measure"); rc != exitStopped {
		t.Fatal("measure")
	}
	r.env["DENDRA_TUNING_APPLY"] = "off"
	d, _, _ := r.deps()
	applyTuningAtStart(d, "text-24gb")
	if _, ok := enginepkg.TuningContext(); ok {
		t.Fatal("the kit installed an engine setting without permission")
	}
	if rc, _, _ := r.run("--measure"); rc != exitRefused {
		t.Fatal("manual measurement bypassed the kit's startup checks")
	}
}

func TestApplyTuningAtStart(t *testing.T) {
	defer enginepkg.SetTuning(nil)
	// body is the request the work model's load sends now: the first request of the paid path.
	var last string
	engineVersion := "0.34.4"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			_, _ = w.Write([]byte(`{"version":"` + engineVersion + `"}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		last = string(b)
		_, _ = w.Write([]byte(`{"response":"","done":true}`))
	}))
	defer srv.Close()
	body := func() string {
		e := &enginepkg.Engine{Name: "ollama", Endpoint: srv.URL, Model: "text-24gb", NumCtx: 4096}
		last = ""
		e.Load()
		return last
	}
	r := newTuneRig(t)
	// No profile: nothing is read, nothing is changed.
	d, _, errb := r.deps()
	applyTuningAtStart(d, "text-24gb")
	if r.runs != 0 || errb.Len() != 0 || strings.Contains(body(), "num_thread") {
		t.Fatalf("no profile: %d card reads, %q", r.runs, errb)
	}
	if rc, _, _ := r.run("--measure"); rc != exitStopped {
		t.Fatal("measure")
	}
	d, _, errb = r.deps()
	applyTuningAtStart(d, "text-24gb")
	if !strings.Contains(body(), `"num_thread":8`) || !strings.Contains(errb.String(), "tuning installed for a context of 4096 tokens: num_thread=8") {
		t.Fatalf("%s %q", body(), errb)
	}
	// The installed tuning remembers the engine version it was measured on: an engine upgraded while the miner runs
	// takes the next load without it.
	engineVersion = "0.35.0"
	if strings.Contains(body(), "num_thread") {
		t.Fatalf("an upgraded engine kept the tuning: %s", last)
	}
	engineVersion = "0.34.4"
	d, _, _ = r.deps()
	applyTuningAtStart(d, "text-24gb")
	if !strings.Contains(body(), `"num_thread":8`) {
		t.Fatalf("not installed again: %s", last)
	}
	// The same profile on a machine that is not the one measured: the engine's defaults, and a reason.
	r.smi = fakeSMI(32607, 300)
	d, _, errb = r.deps()
	applyTuningAtStart(d, "text-24gb")
	if strings.Contains(body(), "num_thread") || !strings.Contains(errb.String(), "measure again") {
		t.Fatalf("%s %q", body(), errb)
	}
	// Turned off by the operator.
	r.smi = fakeSMI(24564, 300)
	r.env[tuneOffEnv] = "1"
	d, _, _ = r.deps()
	applyTuningAtStart(d, "text-24gb")
	if strings.Contains(body(), "num_thread") {
		t.Fatalf("applied while off: %s", body())
	}
	delete(r.env, tuneOffEnv)
	// A file that is not a profile: the defaults, and it is reported.
	entries, _ := os.ReadDir(r.dir)
	_ = os.WriteFile(filepath.Join(r.dir, entries[0].Name()), []byte("num_thread=8"), 0o600)
	d, _, errb = r.deps()
	applyTuningAtStart(d, "text-24gb")
	if strings.Contains(body(), "num_thread") || !strings.Contains(errb.String(), "tuning not applied") {
		t.Fatalf("%s %q", body(), errb)
	}
	// The engine does not answer when the miner starts: the defaults, and it is reported.
	if rc, _, _ := r.run("--measure"); rc != exitStopped {
		t.Fatal("measure again")
	}
	r.version = ""
	d, _, errb = r.deps()
	applyTuningAtStart(d, "text-24gb")
	if strings.Contains(body(), "num_thread") || !strings.Contains(errb.String(), "tuning not applied") {
		t.Fatalf("%s %q", body(), errb)
	}
}

// The tuning is measured at one context and installed at the start, before the serve gate has read the registry's: the
// first pass compares the two and drops a tuning that could never apply, and says so. A matching context keeps it, and
// so does a pass with no gate (no context).
func TestTuningContextIsConfirmedAgainstTheRegistrys(t *testing.T) {
	defer enginepkg.SetTuning(nil)
	install := func() {
		enginepkg.SetTuning(&enginepkg.Tuning{Model: "text-24gb", ForContext: 4096, NumThread: 8})
	}
	var b bytes.Buffer
	install()
	confirmTuningContext(&b, 4096)
	confirmTuningContext(&b, 0)
	if _, ok := enginepkg.TuningContext(); !ok || b.Len() != 0 {
		t.Fatalf("a matching context dropped it: %q", b.String())
	}
	confirmTuningContext(&b, 8192)
	if _, ok := enginepkg.TuningContext(); ok || !strings.Contains(b.String(), "measured at a context of 4096 tokens, the registry pins 8192") {
		t.Fatalf("a registry at another context kept it: %q", b.String())
	}
	// With none installed nothing is said.
	b.Reset()
	confirmTuningContext(&b, 8192)
	if b.Len() != 0 {
		t.Fatalf("%q", b.String())
	}
}

// The pass that reads the registry's context confirms the tuning: a tuning measured at another context is dropped there.
func TestServesDropsATuningMeasuredAtAnotherContext(t *testing.T) {
	defer enginepkg.SetTuning(nil)
	enginepkg.SetTuning(&enginepkg.Tuning{Model: "text-a:latest", ForContext: 4096, NumThread: 8})
	m := &miner{model: "text-a", engine: engine{Name: "ollama", Model: "text-a:latest"}}
	m.serving.gate = &fixedGate{v: served(4096)}
	if !m.serves() {
		t.Fatal("not served")
	}
	if _, ok := enginepkg.TuningContext(); !ok {
		t.Fatal("a tuning at the registry's context was dropped")
	}
	m.serving.gate = &fixedGate{v: served(8192)}
	if !m.serves() {
		t.Fatal("not served")
	}
	if _, ok := enginepkg.TuningContext(); ok {
		t.Fatal("a tuning measured at another context is still installed")
	}
}
