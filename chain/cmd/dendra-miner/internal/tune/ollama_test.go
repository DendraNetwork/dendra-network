package tune

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
)

// fakeOllama answers the two calls of the runner and keeps what it was asked.
type fakeOllama struct {
	generate string // the body of the /api/generate answer
	ps       string // the body of the /api/ps answer
	status   int
	sent     []map[string]any
	urls     []string
	failPS   bool
}

func (f *fakeOllama) do(method, url string, body []byte, _ map[string]string, _ time.Duration) ([]byte, int, error) {
	f.urls = append(f.urls, method+" "+url)
	st := f.status
	if st == 0 {
		st = 200
	}
	switch {
	case strings.HasSuffix(url, "/api/generate"):
		var m map[string]any
		if err := json.Unmarshal(body, &m); err != nil {
			return nil, 0, err
		}
		f.sent = append(f.sent, m)
		return []byte(f.generate), st, nil
	case strings.HasSuffix(url, "/api/ps"):
		if f.failPS {
			return nil, 0, errors.New("connection refused")
		}
		return []byte(f.ps), 200, nil
	}
	return nil, 404, nil
}

const okGenerate = `{"model":"text-24gb","response":"2, 3, 5, 7","done":true,"eval_count":40,"eval_duration":2000000000}`
const okPS = `{"models":[{"name":"text-24gb","model":"text-24gb","size":19000000000,"size_vram":18874368000}]}`

func TestKitModelWithImplicitTag(t *testing.T) {
	f := &fakeOllama{generate: okGenerate, ps: strings.ReplaceAll(okPS, "text-24gb", "text-24gb:latest")}
	r := OllamaRunner{Endpoint: "http://engine", Model: "text-24gb", NumCtx: 4096, Do: f.do}
	if s, err := r.Run(Settings{}, "primes?"); err != nil || s.PeakMB != 18000 {
		t.Fatalf("the kit requested an untagged model: %+v %v", s, err)
	}
}

func TestOllamaRunnerSendsTheMinersRequestPlusTheSetting(t *testing.T) {
	f := &fakeOllama{generate: okGenerate, ps: okPS}
	r := OllamaRunner{Endpoint: "http://engine:11434/", Model: "text-24gb", NumCtx: 4096, Do: f.do}
	sm, err := r.Run(Settings{NumThread: 8, NumGPU: gpuOf(0)}, "primes?")
	if err != nil {
		t.Fatal(err)
	}
	if sm.Output != "2, 3, 5, 7" || sm.Tokens != 40 || sm.Words != 4 || sm.Duration != 2*time.Second || sm.rate() != 20 {
		t.Fatalf("%+v", sm)
	}
	if sm.PeakMB != 18000 { // 18874368000 bytes of the card, in MiB
		t.Fatalf("peak %d MB", sm.PeakMB)
	}
	if f.urls[0] != "POST http://engine:11434/api/generate" || f.urls[1] != "GET http://engine:11434/api/ps" {
		t.Fatalf("%v", f.urls)
	}
	// The request is the engine client's own for a job answered without reasoning, with the two options added.
	own, _ := engine.MeasurementRequest("text-24gb", "primes?", AnswerTokens, 4096)
	var want map[string]any
	_ = json.Unmarshal(own, &want)
	got := f.sent[0]
	opts := got["options"].(map[string]any)
	wantOpts := want["options"].(map[string]any)
	for k, v := range wantOpts {
		if opts[k] != v {
			t.Errorf("option %s: %v, the miner sends %v", k, opts[k], v)
		}
	}
	if len(opts) != len(wantOpts)+2 || opts["num_thread"] != float64(8) || opts["num_gpu"] != float64(0) {
		t.Fatalf("%v", opts)
	}
	for _, k := range []string{"model", "prompt", "stream", "think"} {
		if got[k] != want[k] {
			t.Errorf("%s: %v, the miner sends %v", k, got[k], want[k])
		}
	}
	// The engine's defaults add nothing.
	if _, err := r.Run(Settings{}, "primes?"); err != nil {
		t.Fatal(err)
	}
	if len(f.sent[1]["options"].(map[string]any)) != len(wantOpts) {
		t.Fatalf("%v", f.sent[1]["options"])
	}
}

// A bench answer may run to AnswerTokens tokens, not the 128 the first version asked for: the quality guard compares
// more decisions.
func TestOllamaRunnerAsksForLongAnswers(t *testing.T) {
	f := &fakeOllama{generate: okGenerate, ps: okPS}
	r := OllamaRunner{Endpoint: "http://e", Model: "text-24gb", NumCtx: 4096, Do: f.do}
	if _, err := r.Run(Settings{}, "p"); err != nil {
		t.Fatal(err)
	}
	if got := f.sent[0]["options"].(map[string]any)["num_predict"]; got != float64(AnswerTokens) || AnswerTokens < 512 {
		t.Fatalf("num_predict %v", got)
	}
	r.Limit = 900
	if _, err := r.Run(Settings{}, "p"); err != nil || f.sent[1]["options"].(map[string]any)["num_predict"] != float64(900) {
		t.Fatalf("%v %v", err, f.sent[1])
	}
}

// A tuning installed in this process (a miner that measures again while it runs) is not on the measurement's request:
// what the engine is asked is the setting under test, never that setting stacked on the installed one.
func TestOllamaRunnerMeasuresTheSettingAloneWhateverIsInstalled(t *testing.T) {
	engine.SetTuning(&engine.Tuning{Model: "text-24gb", ForContext: 4096, NumThread: 4, NumGPU: gpuOf(3)})
	defer engine.SetTuning(nil)
	f := &fakeOllama{generate: okGenerate, ps: okPS}
	r := OllamaRunner{Endpoint: "http://e", Model: "text-24gb", NumCtx: 4096, Do: f.do}
	if _, err := r.Run(Settings{NumThread: 8}, "p"); err != nil {
		t.Fatal(err)
	}
	opts := f.sent[0]["options"].(map[string]any)
	if opts["num_thread"] != float64(8) || opts["num_gpu"] != nil {
		t.Fatalf("%v", opts)
	}
	if _, err := r.Run(Settings{}, "p"); err != nil {
		t.Fatal(err)
	}
	if o := f.sent[1]["options"].(map[string]any); o["num_thread"] != nil || o["num_gpu"] != nil {
		t.Fatalf("the engine's defaults were measured with the installed tuning: %v", o)
	}
}

// A setting that names an option the miner sets itself is refused rather than sent.
func TestOllamaRunnerNeverReplacesAnOptionOfTheMiner(t *testing.T) {
	f := &fakeOllama{generate: okGenerate, ps: okPS}
	r := OllamaRunner{Endpoint: "http://e", Model: "text-24gb", NumCtx: 4096, Do: f.do}
	body, err := r.Body(Settings{NumThread: 8}, "p")
	if err != nil || !strings.Contains(string(body), `"num_thread":8`) {
		t.Fatalf("%s %v", body, err)
	}
}

func TestOllamaRunnerFailsOnAnythingItCannotReadWhole(t *testing.T) {
	for name, f := range map[string]*fakeOllama{
		"engine error status": {generate: okGenerate, ps: okPS, status: 500},
		"not json":            {generate: "pong", ps: okPS},
		"no speed":            {generate: `{"response":"x","done":true}`, ps: okPS},
		"zero duration":       {generate: `{"response":"x","done":true,"eval_count":5,"eval_duration":0}`, ps: okPS},
		"no answer":           {generate: `{"response":"","done":true,"eval_count":5,"eval_duration":1000}`, ps: okPS},
		"model not loaded":    {generate: okGenerate, ps: `{"models":[]}`},
		"another model":       {generate: okGenerate, ps: `{"models":[{"name":"x","model":"x","size":1048576}]}`},
		"no size":             {generate: okGenerate, ps: `{"models":[{"name":"text-24gb","model":"text-24gb"}]}`},
		"ps unreachable":      {generate: okGenerate, ps: okPS, failPS: true},
		"ps not json":         {generate: okGenerate, ps: `[]`},
	} {
		if _, err := (OllamaRunner{Endpoint: "http://e", Model: "text-24gb", NumCtx: 4096, Do: f.do}).Run(Settings{}, "p"); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// A model on the CPU only reports its whole size.
	f := &fakeOllama{generate: okGenerate, ps: `{"models":[{"name":"text-24gb","model":"text-24gb","size":2097152,"size_vram":0}]}`}
	if sm, err := (OllamaRunner{Endpoint: "http://e", Model: "text-24gb", NumCtx: 4096, Do: f.do}).Run(Settings{}, "p"); err != nil || sm.PeakMB != 2 {
		t.Fatalf("%+v %v", sm, err)
	}
}

func TestTuneAgainstAnOllamaThatMovesWithTheOptions(t *testing.T) {
	// The whole path: the runner, the search and the fake engine's answer to each setting, as the benches of the verb
	// rely on it.
	f := &fakeOllama{ps: okPS}
	do := func(method, url string, body []byte, h map[string]string, d time.Duration) ([]byte, int, error) {
		if strings.HasSuffix(url, "/api/generate") {
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			opts := m["options"].(map[string]any)
			dur := 4000000000
			if opts["num_thread"] == float64(8) {
				dur = 2000000000
			}
			f.generate = `{"response":"2, 3, 5, 7","done":true,"eval_count":40,"eval_duration":` + itoa(dur) + `}`
		}
		return f.do(method, url, body, h, d)
	}
	out := Tune(OllamaRunner{Endpoint: "http://e", Model: "text-24gb", NumCtx: 4096, Do: do}, Axes{Threads: []int{4, 8}}, Limits{MemoryMB: 20000, Prompts: []string{"p"}})
	if out.Best.NumThread != 8 || out.BestRate < 19.9 || out.PeakMB != 18000 {
		t.Fatalf("%+v", out)
	}
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }
