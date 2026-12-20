package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// Every request that loads a served model on its engine carries the context the serve gate set (num_ctx), so
// that Ollama does not load the model a second time with another context, and the judge's memory guard counts
// the cache of that context and of the engine's parallel slots (DENDRA_JUDGE_PARALLEL_SLOTS, the variable the
// compose file gives the engine), not of variables the miner's environment does not hold.

const fakeMeminfo = `MemTotal:       999999999 kB
MemAvailable:   999999999 kB
Active(file):   0 kB
`

// loadEngine is an engine that holds judge-1 (1000 MiB) and work-model (500 MiB), two blocks of 8 KV heads of
// 128 + 128, and records the options of every request by path.
type loadEngine struct {
	mu   sync.Mutex
	opts map[string][]map[string]any
}

func newLoadEngine(t *testing.T) (*loadEngine, string) {
	t.Helper()
	e := &loadEngine{opts: map[string][]map[string]any{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			_, _ = io.WriteString(w, `{"models":[]}`)
		case "/api/tags":
			_, _ = io.WriteString(w, `{"models":[{"name":"judge-1:latest","size":1048576000},{"name":"work-model:latest","size":524288000}]}`)
		case "/api/show":
			_, _ = io.WriteString(w, `{"model_info":{"general.architecture":"llama","llama.block_count":2,`+
				`"llama.attention.key_length":128,"llama.attention.value_length":128,"llama.attention.head_count_kv":8}}`)
		case "/api/generate", "/api/embed":
			var d struct {
				Options map[string]any `json:"options"`
			}
			_ = json.NewDecoder(r.Body).Decode(&d)
			e.mu.Lock()
			e.opts[r.URL.Path] = append(e.opts[r.URL.Path], d.Options)
			e.mu.Unlock()
			if r.URL.Path == "/api/embed" {
				chatModelCannotEmbed(w)
				return
			}
			_, _ = io.WriteString(w, `{"response":"","load_duration":1000,"prompt_eval_count":3}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte(fakeMeminfo), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_MEMWATCH_PROC_ROOT", root)
	t.Setenv("DENDRA_STATUS_FILE", filepath.Join(root, "absent.json"))
	t.Setenv("OLLAMA_CONTEXT_LENGTH", "")
	t.Setenv("DENDRA_JUDGE_NUM_PARALLEL", "")
	return e, srv.URL
}

func (e *loadEngine) numCtx(t *testing.T, path string) []any {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []any
	for _, o := range e.opts[path] {
		out = append(out, o["num_ctx"])
	}
	return out
}

// The judge's load and unload carry the judge record's context, and the raw count carries the work record's context.
func TestJudgeLoadsWithTheRecordContext(t *testing.T) {
	eng, url := newLoadEngine(t)
	t.Setenv("DENDRA_JUDGE_ENDPOINT", url)
	t.Setenv("DENDRA_JUDGE_PARALLEL_SLOTS", "4")
	e := &judgeEngine{endpoint: url, model: "judge-1", timeout: judgeDuration(5), numCtx: 8192,
		reference: engine{Name: "ollama", Endpoint: url, Model: "work-model", EmbedMode: "hash", NumCtx: 2048}}
	l := newJudgeLedger("judge", "test", false)
	if err := e.beforeAudit(&l); err != nil {
		t.Fatal(err)
	}
	if n, ok, err := e.count("an answer"); err != nil || !ok || n != 3 {
		t.Fatalf("count: %d, %t, %v", n, ok, err)
	}
	e.reference.Endpoint = "http://127.0.0.1:9" // a judge on its own engine unloads its model after the pass
	e.afterPass()
	if got := eng.numCtx(t, "/api/generate"); len(got) != 3 || got[0] != 8192.0 || got[1] != 2048.0 || got[2] != 8192.0 {
		t.Fatalf("load, count and unload num_ctx %v, want 8192, 2048, 8192", got)
	}
	if got := eng.numCtx(t, "/api/embed"); len(got) != 0 {
		t.Fatalf("unexpected embedding requests: %v", got)
	}
}

// The footprint of a model is its file and the cache of its record's context times the engine's parallel slots:
// the judge's engine reads DENDRA_JUDGE_PARALLEL_SLOTS, a judge on the work engine DENDRA_ENGINE_PARALLEL_SLOTS.
func TestJudgeFootprintReadsTheRecord(t *testing.T) {
	_, url := newLoadEngine(t)
	e := &judgeEngine{endpoint: url, model: "judge-1", numCtx: 8192,
		reference: engine{Name: "ollama", Endpoint: url, Model: "work-model", NumCtx: 2048}}
	// 16 heads x 256 x context x slots x 2 bytes.
	t.Setenv("DENDRA_JUDGE_ENDPOINT", url)
	t.Setenv("DENDRA_JUDGE_PARALLEL_SLOTS", "4")
	if mb, lower := e.footprint("judge-1"); mb != 1000+256 || lower {
		t.Fatalf("judge footprint %d MiB (lower %v), want 1256", mb, lower)
	}
	if mb, lower := e.footprint("work-model"); mb != 500+64 || lower {
		t.Fatalf("work model footprint %d MiB (lower %v), want 564", mb, lower)
	}
	t.Setenv("DENDRA_JUDGE_ENDPOINT", "")
	t.Setenv("DENDRA_ENGINE_PARALLEL_SLOTS", "2")
	if mb, _ := e.footprint("judge-1"); mb != 1000+128 {
		t.Fatalf("judge on the work engine: %d MiB, want 1128", mb)
	}
}

// The daemon's presence probe loads the served model: it carries the context the gate set.
func TestPresenceProbeImposesTheContext(t *testing.T) {
	eng, url := newLoadEngine(t)
	m := &miner{engine: engine{Name: "ollama", Endpoint: url, Model: "work-model", EmbedMode: "hash", NumCtx: 8192}}
	m.newProver(nil).Probe()
	if got := eng.numCtx(t, "/api/generate"); len(got) == 0 || got[0] != 8192.0 {
		t.Fatalf("probe num_ctx %v, want 8192", got)
	}
}
