package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

// reloadingOptions are the runner options of Ollama (api.Runner): the engine keeps one runner of a model loaded and
// loads it again when a request names a different value of any of them (runnerRef.needsReload, server/sched.go). The
// sampling options (temperature, top_k, seed, num_predict) are not among them.
var reloadingOptions = []string{"num_ctx", "num_batch", "num_gpu", "main_gpu", "low_vram", "f16_kv", "logits_all",
	"vocab_only", "use_mmap", "use_mlock", "num_thread"}

// recordingEngine is a fake Ollama that does what matters to a miner: it keeps one runner per model, counts a reload
// each time a request to the model names other runner options than the loaded ones.
type recordingEngine struct {
	mu      sync.Mutex
	runners map[string]string // model -> the runner options it is loaded with
	reloads map[string][]string
	seen    map[string][]map[string]any // model -> options of every request, in order
	paths   map[string]int
}

func newRecordingEngine() *recordingEngine {
	return &recordingEngine{runners: map[string]string{}, reloads: map[string][]string{}, seen: map[string][]map[string]any{}, paths: map[string]int{}}
}

func runnerOf(options map[string]any) string {
	var parts []string
	for _, k := range reloadingOptions {
		if v, ok := options[k]; ok {
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

func (f *recordingEngine) handler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/ps" {
		f.mu.Lock()
		defer f.mu.Unlock()
		var rows []object
		for model, requests := range f.seen {
			rows = append(rows, object{"name": model, "context_length": requests[len(requests)-1]["num_ctx"]})
		}
		_ = json.NewEncoder(w).Encode(object{"models": rows})
		return
	}
	b, _ := io.ReadAll(r.Body)
	var body struct {
		Model    string         `json:"model"`
		Prompt   string         `json:"prompt"`
		Raw      bool           `json:"raw"`
		Truncate *bool          `json:"truncate"`
		Think    bool           `json:"think"`
		Options  map[string]any `json:"options"`
	}
	_ = json.Unmarshal(b, &body)
	f.mu.Lock()
	f.paths[r.URL.Path]++
	f.seen[body.Model] = append(f.seen[body.Model], body.Options)
	sig := runnerOf(body.Options)
	if old, loaded := f.runners[body.Model]; loaded && old != sig {
		f.reloads[body.Model] = append(f.reloads[body.Model], r.URL.Path+": "+old+" -> "+sig)
	}
	f.runners[body.Model] = sig
	f.mu.Unlock()
	switch r.URL.Path {
	case "/api/embed":
		chatModelCannotEmbed(w)
	case "/api/generate":
		if body.Raw {
			n := len(strings.Fields(body.Prompt)) + 1
			if window, ok := body.Options["num_ctx"].(float64); ok && n > int(window) {
				if body.Truncate != nil && !*body.Truncate {
					judgeContextError(w, n, int(window), "exceed_context_size_error")
					return
				}
				n = int(window)
			}
			_, _ = fmt.Fprintf(w, `{"prompt_eval_count": %d}`, n)
			return
		}
		if body.Think {
			http.Error(w, "this model does not reason", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"response": "fine", "prompt_eval_count": 3, "eval_count": 5, "done": true}`))
	default:
		http.NotFound(w, r)
	}
}

func installWorkTuning(t *testing.T) {
	t.Helper()
	gpu := 20
	t.Cleanup(func() { enginepkg.SetTuning(nil) })
	enginepkg.SetTuning(&enginepkg.Tuning{Model: "work", ForContext: 4096, NumThread: 8, NumGPU: &gpu})
}

// On one engine and one model, every request the miner sends carries the same runner options, so the engine never
// loads the model again between two of them: the load, the reasoning of a paid job and its fall back, the presence
// probe, the judge's reference generation, its token count and the redo's reference. The tuning is on all of them.
func TestEveryRequestToTheWorkModelKeepsOneRunner(t *testing.T) {
	f := newRecordingEngine()
	endpoint := judgeTestHTTP(t, f.handler)
	installWorkTuning(t)
	work := engine{Name: "ollama", Endpoint: endpoint, Model: "work", NumCtx: 4096}
	if !work.Load() {
		t.Fatal("load")
	}
	if _, _, _, err := work.Answer("a question", 64, 5*time.Second); err != nil { // reasoning refused, then the fall back
		t.Fatal(err)
	}
	probe := presence.Generator{Endpoint: endpoint, Model: "work", Context: func() int { return work.NumCtx }}
	if _, err := probe.Generate("probe", 16, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	j := &judgeEngine{endpoint: endpoint, model: "judge-1", numCtx: 8192, reference: work}
	if _, ok, err := j.count("an answer of a few words"); err != nil || !ok {
		t.Fatalf("count: %v %v", ok, err)
	}
	if _, err := j.generate("a question", nil, 0); err != nil {
		t.Fatalf("generate: %v", err)
	}
	if _, _, _, err := j.reference.Generate("redo", 64, 0); err != nil { // the redo's reference (judge_redo.go)
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paths["/api/embed"] != 0 || f.paths["/api/generate"] != 7 {
		t.Fatalf("the bench did not reach every request: %v", f.paths)
	}
	if len(f.reloads["work"]) != 0 {
		t.Fatalf("the work model was loaded again: %v", f.reloads["work"])
	}
	for i, o := range f.seen["work"] {
		if o["num_thread"] != float64(8) || o["num_gpu"] != float64(20) || o["num_ctx"] != float64(4096) || o["num_batch"] != nil {
			t.Errorf("request %d to the work model: %v", i, o)
		}
	}
}

// The judge must count the same number of tokens with and without tuning, including answers that exceed the window.
func TestTheJudgesTokenCountIsIdenticalWithAndWithoutTheTuning(t *testing.T) {
	f := newRecordingEngine()
	endpoint := judgeTestHTTP(t, f.handler)
	j := &judgeEngine{endpoint: endpoint, model: "judge-1", numCtx: 8192,
		reference: engine{Name: "ollama", Endpoint: endpoint, Model: "work", NumCtx: 4096}}
	lengths := []int{1, 2, 3, 7, 64, 255, 256, 257, 511, 512, 513, 1000, 1024, 2047, 2048, 2049, 3000, 4096}
	count := func() map[int]string {
		out := map[int]string{}
		for _, n := range lengths {
			c, ok, err := j.count(strings.Repeat("word ", n))
			out[n] = fmt.Sprint(c, ok, err)
		}
		return out
	}
	plain := count()
	installWorkTuning(t)
	tuned := count()
	for _, n := range lengths {
		if plain[n] != tuned[n] || plain[n] != fmt.Sprint(n+1, true, nil) {
			t.Errorf("%d tokens: plain %s, tuned %s", n, plain[n], tuned[n])
		}
	}
}

// The judge's own model, on its own engine, takes none of the work model's tuning, and the CPU judge (another engine,
// loop.go) neither: only the model the tuning was measured on is tuned.
func TestAnotherModelAtTheSameContextTakesNoTuning(t *testing.T) {
	f := newRecordingEngine()
	endpoint := judgeTestHTTP(t, f.handler)
	installWorkTuning(t)
	other := engine{Name: "ollama", Endpoint: endpoint, Model: "judge-model", NumCtx: 4096}
	if _, _, _, err := other.Generate("p", 16, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	j := &judgeEngine{endpoint: endpoint, model: "judge-1", numCtx: 8192, reference: other}
	if _, ok, err := j.count("an answer"); err != nil || !ok {
		t.Fatalf("count: %v %v", ok, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, o := range f.seen["judge-model"] {
		if o["num_thread"] != nil || o["num_gpu"] != nil || o["num_batch"] != nil {
			t.Errorf("request %d to another model: %v", i, o)
		}
	}
	if len(f.seen["judge-model"]) != 2 {
		t.Fatalf("%v", f.seen)
	}
}
