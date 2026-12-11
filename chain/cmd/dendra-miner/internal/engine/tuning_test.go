package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func gpu(n int) *int { return &n }

// With no tuning installed, a request is what it was before G140: the same options, the same bytes.
func TestNoTuningLeavesTheRequestAsItWas(t *testing.T) {
	SetTuning(nil)
	got, err := GenerationRequest("text-24gb", "hello", 128, 4096)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"model":"text-24gb","options":{"num_ctx":4096,"num_predict":128,"seed":0,"temperature":0,"top_k":1},"prompt":"hello","stream":false,"think":false}`
	if string(got) != want {
		t.Fatalf("%s", got)
	}
}

func installed(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { SetTuning(nil) })
	SetTuning(&Tuning{Model: "text-24gb", ForContext: 4096, NumThread: 8, NumGPU: gpu(0)})
}

func optionsOf(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var req struct{ Options map[string]any }
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatal(err)
	}
	return req.Options
}

func tuned(o map[string]any) bool { return o["num_thread"] != nil || o["num_gpu"] != nil }

// The tuning is never the prompt batch: no option of it reaches num_batch, whatever is installed.
func TestTheTuningNeverNamesThePromptBatch(t *testing.T) {
	installed(t)
	for name, o := range map[string]map[string]any{
		"request": optionsOf(t, mustBody(GenerationRequest("text-24gb", "hello", 128, 4096))),
		"reason":  generationOptions(128, 4096),
		"judge": func() map[string]any {
			m := map[string]any{"num_ctx": 4096}
			ApplyTuning(m, "text-24gb", 4096)
			return m
		}(),
	} {
		if _, ok := o["num_batch"]; ok || !tuned(o) {
			t.Errorf("%s: %v", name, o)
		}
	}
}

func mustBody(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// Every request to the work model carries the tuning, the reasoning request included, and what the miner sets is
// untouched.
func TestTuningReachesEveryRequestOfTheWorkModel(t *testing.T) {
	installed(t)
	o := generationOptions(128, 4096)
	if o["num_thread"] != 8 || o["num_gpu"] != 0 {
		t.Fatalf("%v", o)
	}
	if o["num_ctx"] != 4096 || o["temperature"] != 0.0 || o["top_k"] != 1 || o["seed"] != 0 || o["num_predict"] != 128 {
		t.Fatalf("%v", o)
	}
	if o := optionsOf(t, mustBody(GenerationRequest("text-24gb", "hello", 128, 4096))); o["num_thread"] != float64(8) || o["num_gpu"] != float64(0) {
		t.Fatalf("%v", o)
	}
	// The measurement is the one request without it: it adds the options of the setting it tries.
	if o := optionsOf(t, mustBody(MeasurementRequest("text-24gb", "hello", 128, 4096))); tuned(o) {
		t.Fatalf("%v", o)
	}
}

// Another model, at the same context, takes none: the work model is named, not guessed from the context.
func TestTheTuningIsOfOneModel(t *testing.T) {
	installed(t)
	if o := optionsOf(t, mustBody(GenerationRequest("another-model", "hello", 128, 4096))); tuned(o) {
		t.Fatalf("%v", o)
	}
	m := map[string]any{"num_ctx": 4096}
	ApplyTuning(m, "another-model", 4096)
	if tuned(m) {
		t.Fatalf("%v", m)
	}
}

// A job whose reasoning is refused is asked again without it, and a probe follows: the three requests carry the same
// runner options, so the engine keeps one runner of the model.
func TestReasoningFallBackAndProbeCarryTheSameRunnerOptions(t *testing.T) {
	installed(t)
	var mu sync.Mutex
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Options map[string]any
			Think   bool
		}
		_ = json.Unmarshal(b, &req)
		mu.Lock()
		got = append(got, req.Options)
		mu.Unlock()
		if req.Think {
			http.Error(w, "no reasoning", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"response":"fine","done":true}`))
	}))
	defer srv.Close()
	e := &Engine{Name: "ollama", Endpoint: srv.URL, Model: "text-24gb", NumCtx: 4096}
	if _, _, _, err := e.Answer("question", 64, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := e.Generate("probe", 16, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("reasoning, fall back, probe: %v", got)
	}
	for i, o := range got {
		if o["num_thread"] != float64(8) || o["num_gpu"] != float64(0) || o["num_ctx"] != float64(4096) {
			t.Errorf("request %d: %v", i, o)
		}
	}
	// An engine that has just refused to reason rests: the next job goes straight to the plain generation.
	got = nil
	e.rest()
	if _, _, _, err := e.Answer("question", 64, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !tuned(got[0]) {
		t.Fatalf("a job answered while the engine rests: %v", got)
	}
}

func TestLoadCarriesTheTuningAndChecksTheEngine(t *testing.T) {
	version := "0.9.1"
	var mu sync.Mutex
	var loads []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/version":
			mu.Lock()
			v := version
			mu.Unlock()
			if v == "" {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"version":"` + v + `"}`))
		case "/api/generate":
			b, _ := io.ReadAll(r.Body)
			var req struct{ Options map[string]any }
			_ = json.Unmarshal(b, &req)
			loads = append(loads, req.Options)
			_, _ = w.Write([]byte(`{"response":"","done":true}`))
		}
	}))
	defer srv.Close()
	e := &Engine{Name: "ollama", Endpoint: srv.URL, Model: "text-24gb", NumCtx: 4096}
	set := func() {
		SetTuning(&Tuning{Model: "text-24gb", ForContext: 4096, EngineVersion: "0.9.1", NumThread: 8})
	}
	defer SetTuning(nil)
	set()
	if !e.Load() || len(loads) != 1 || loads[0]["num_thread"] != float64(8) {
		t.Fatalf("an unchanged engine: %v", loads)
	}
	// The engine was upgraded while the miner ran: the next load drops the tuning, and says so.
	mu.Lock()
	version = "0.9.2"
	mu.Unlock()
	if !e.Load() || len(loads) != 2 || tuned(loads[1]) {
		t.Fatalf("an upgraded engine: %v", loads)
	}
	if _, ok := TuningContext(); ok {
		t.Fatal("the tuning is still installed")
	}
	// An engine whose version cannot be read is not the one measured either.
	mu.Lock()
	version = "0.9.1"
	mu.Unlock()
	set()
	mu.Lock()
	version = ""
	mu.Unlock()
	e.Load()
	if _, ok := TuningContext(); ok {
		t.Fatal("an unreadable engine kept the tuning")
	}
	// A tuning with no version to check is left alone; so is the tuning of another model.
	SetTuning(&Tuning{Model: "text-24gb", ForContext: 4096, NumThread: 8})
	e.Load()
	if _, ok := TuningContext(); !ok {
		t.Fatal("a tuning with no engine version was dropped")
	}
	set()
	other := &Engine{Name: "ollama", Endpoint: srv.URL, Model: "another-model", NumCtx: 4096}
	other.Load()
	if _, ok := TuningContext(); !ok {
		t.Fatal("the load of another model dropped the tuning")
	}
}

func TestTuningAppliesToTheContextItWasMeasuredAtAndToNoOther(t *testing.T) {
	defer SetTuning(nil)
	SetTuning(&Tuning{Model: "m", ForContext: 4096, NumThread: 8})
	for _, ctx := range []int{0, 2048, 8192} {
		if o := generationOptions(128, ctx); len(o) != len(generationOptionsWithout(128, ctx)) {
			t.Errorf("context %d: %v", ctx, o)
		}
	}
}

// generationOptionsWithout is the options of a request as they were before the tuning existed.
func generationOptionsWithout(tokens, numCtx int) map[string]any {
	o := map[string]any{"temperature": 0.0, "top_k": 1, "seed": 0, "num_predict": tokens}
	if numCtx > 0 {
		o["num_ctx"] = numCtx
	}
	return o
}

func TestTuningNeverReplacesAnOptionTheMinerSets(t *testing.T) {
	defer SetTuning(nil)
	SetTuning(&Tuning{Model: "m", ForContext: 4096, NumThread: 8})
	opts := map[string]any{"num_thread": 2}
	applyTuning(opts, 4096)
	if opts["num_thread"] != 2 {
		t.Fatalf("%v", opts)
	}
}

func TestATuningOutOfRangeIsNotInstalled(t *testing.T) {
	defer SetTuning(nil)
	for name, tn := range map[string]*Tuning{
		"no context":      {Model: "m", NumThread: 8},
		"no model":        {ForContext: 4096, NumThread: 8},
		"negative thread": {Model: "m", ForContext: 4096, NumThread: -1},
		"negative layers": {Model: "m", ForContext: 4096, NumGPU: gpu(-1)},
		"nil":             nil,
	} {
		SetTuning(&Tuning{Model: "m", ForContext: 4096, NumThread: 8})
		SetTuning(tn)
		if o := generationOptions(128, 4096); o["num_thread"] != nil {
			t.Errorf("%s: installed", name)
		}
	}
}

func TestTheInstalledTuningIsACopy(t *testing.T) {
	defer SetTuning(nil)
	n := 20
	tn := &Tuning{Model: "m", ForContext: 4096, NumGPU: &n}
	SetTuning(tn)
	n = 99
	if o := generationOptions(128, 4096); o["num_gpu"] != 20 {
		t.Fatalf("%v", o)
	}
}
