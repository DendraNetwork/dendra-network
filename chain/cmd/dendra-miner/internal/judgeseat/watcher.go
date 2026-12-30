package judgeseat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// mib returns a JSON integer of bytes above zero, in MiB, or nil.
func mib(v any) *int64 {
	n, ok := wholeOf(v)
	if !ok {
		return nil
	}
	return i64(n / (1 << 20))
}

// ModelLoaded returns (loaded, engine size MiB, why). loaded is nil when the engine's
// /api/ps was not read, or no model is named.
func ModelLoaded(endpoint, model string) (*bool, *int64, string) {
	return modelLoaded(endpoint, model, false)
}

// WorkLoaded also checks the placement when the miner serves work on a card.
func WorkLoaded(endpoint, model string, card bool) (*bool, string) {
	loaded, _, why := modelLoaded(endpoint, model, card)
	return loaded, why
}

func modelLoaded(endpoint, model string, card bool) (*bool, *int64, string) {
	if model == "" {
		return nil, nil, "no judge model named"
	}
	doc, err := engineGet(endpoint, "/api/ps", 5*time.Second)
	if err != nil {
		return nil, nil, fmt.Sprintf("/api/ps not read (%s)", errorWord(err))
	}
	if _, isObject := doc.(map[string]any); !isObject {
		return nil, nil, "/api/ps is not a JSON object"
	}
	m := listed(doc, model)
	if m == nil {
		no := false
		return &no, nil, ""
	}
	if card {
		for _, field := range []string{"size", "size_vram"} {
			if _, ok := wholeOf(m[field]); !ok {
				return nil, nil, fmt.Sprintf("the work model %s reports %s=%v in /api/ps. It needs a positive byte count. Check GPU access with nvidia-smi and reload the model.", model, field, m[field])
			}
		}
	}
	yes := true
	return &yes, mib(m["size"]), ""
}

// ModelFileMB returns the size of the model's file as the engine lists it (/api/tags).
func ModelFileMB(endpoint, model string) *int64 {
	if model == "" {
		return nil
	}
	doc, err := engineGet(endpoint, "/api/tags", 5*time.Second)
	if err != nil {
		return nil
	}
	if _, isObject := doc.(map[string]any); !isObject {
		return nil
	}
	m := listed(doc, model)
	if m == nil {
		return nil
	}
	return mib(m["size"])
}

func enginePost(endpoint, path string, payload map[string]any, timeout time.Duration) (any, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return engineReply(wire.HTTPJSON("POST", Norm(endpoint)+path, body, nil, timeout))
}

// ModelInfo returns the engine's metadata of the model (`model_info` of /api/show).
func ModelInfo(endpoint, model string) map[string]any {
	if model == "" {
		return nil
	}
	doc, err := enginePost(endpoint, "/api/show", map[string]any{"model": model}, 5*time.Second)
	if err != nil {
		return nil
	}
	d, _ := doc.(map[string]any)
	info, _ := d["model_info"].(map[string]any)
	return info
}

// UnloadModel requests eviction after the current call finishes and returns a reason on failure.
func UnloadModel(endpoint, model string) string {
	_, err := enginePost(endpoint, "/api/generate", map[string]any{"model": model, "prompt": "", "stream": false,
		"keep_alive": 0, "options": map[string]any{}}, 30*time.Second)
	if err != nil {
		return errorWord(err)
	}
	return ""
}

// ReadJudgeState returns the judge's state document or nil.
func ReadJudgeState(getenv func(string) string) map[string]any {
	path := getenv("DENDRA_JUDGE_STATE_FILE")
	if path == "" {
		path = "/tmp/dendra-judge-state.json"
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	d, err := wire.Parse(b)
	if err != nil {
		return nil
	}
	return d
}

// ModelNamed returns the model the judge resolved, else the kit's names. In one
// process the judge task says it (Judge) before its state file does.
func ModelNamed(getenv func(string) string, state func() map[string]any, judge *Judge) func() string {
	return func() string {
		if m, _ := judge.Model(); m != "" {
			return m
		}
		if state != nil {
			if s, ok := state()["model"].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		if s := strings.TrimSpace(getenv("DENDRA_JUDGE_MODEL_OVERRIDE")); s != "" {
			return s
		}
		return strings.TrimSpace(getenv("DENDRA_JUDGE_MODEL_ID"))
	}
}

// Watcher monitors memory pressure and controls judge model loading.
type Watcher struct {
	Getenv func(string) string
	// Clock returns Unix time in seconds.
	Clock func() float64
	// Root is the tree /proc is read under; "" reads DENDRA_MEMWATCH_PROC_ROOT, then "/".
	Root string
	// Endpoint is the judge engine; "" is JudgeEndpoint of the environment, read at each call.
	Endpoint string
	Model    func() string
	State    func() map[string]any
	Publish  func(map[string]any) error
	Log      func(string)

	mu      sync.Mutex
	mw      *MemWatch
	conf    Settings
	stopped bool
	// kvMu guards the per-model context cache. Read the engine without holding mu.
	kvMu    sync.Mutex
	kvModel string
	kv      *int64
}

// For creates a memory guard only for processes with a judge role.
func For(roleOn bool, w *Watcher) *Watcher {
	if !roleOn {
		return nil
	}
	if w.Getenv == nil {
		w.Getenv = os.Getenv
	}
	if w.Clock == nil {
		w.Clock = func() float64 { return float64(time.Now().UnixNano()) / 1e9 }
	}
	conf, err := ReadSettings(w.Getenv)
	why := ""
	if err != nil {
		why = err.Error()
		conf = defaultSettings(w.Getenv)
	}
	w.conf = conf
	w.mw = NewMemWatch(conf, w.Clock(), why)
	if why != "" {
		w.log(fmt.Sprintf("[memwatch] WARNING: the judge's memory settings are written wrong (%s). No judge model is loaded until they are fixed: the juror abstains on every audit at stage %s, and the heartbeat says so (judge_memory.settings_error). Fix the value in the kit's .env and restart.", why, StageSettings))
	}
	return w
}

func (w *Watcher) log(s string) {
	if w.Log != nil {
		w.Log(s)
	}
}

func (w *Watcher) root() string {
	if w.Root != "" {
		return w.Root
	}
	if r := strings.TrimSpace(w.Getenv("DENDRA_MEMWATCH_PROC_ROOT")); r != "" {
		return r
	}
	return "/"
}

func (w *Watcher) endpoint() string {
	if w.Endpoint != "" {
		return Norm(w.Endpoint)
	}
	return JudgeEndpoint(w.Getenv)
}

func (w *Watcher) model() string {
	if w.Model == nil {
		return ""
	}
	return w.Model()
}

// estimate reads the file size and caches the context cost per model. Use the declared footprint
// only while the engine supplies no cache size.
func (w *Watcher) estimate(ep, model string) (*int64, *int64, *int64) {
	file := ModelFileMB(ep, model)
	ctx, par := contextTokens(w.Getenv), numParallel(w.Getenv)
	w.kvMu.Lock()
	defer w.kvMu.Unlock()
	if w.kvModel != model || w.kv == nil {
		w.kvModel, w.kv = model, KVCacheMB(ModelInfo(ep, model), ctx, par)
	}
	var decl *int64
	if w.kv == nil && file != nil {
		decl = DeclaredFootprint(model, ctx, par, file)
	}
	return file, w.kv, decl
}

// Step samples memory, acts on the decision and publishes the result once per period.
func (w *Watcher) Step() []string {
	now := w.Clock()
	ep := w.endpoint()
	model := w.model()
	r := ReadReadings(w.root(), now)
	loaded, size, _ := ModelLoaded(ep, model)
	var file, kv, decl *int64
	if size == nil {
		file, kv, decl = w.estimate(ep, model)
	}
	var counters map[string]any
	if w.State != nil {
		counters, _ = w.State()["counters"].(map[string]any)
	}
	w.mu.Lock()
	if counters != nil {
		if fresh := w.mw.NoteJuror(counters); fresh != 0 {
			w.mw.NoteOOM(now, "the juror's engine")
		}
	}
	actions := w.mw.Observe(r, loaded, size, file, now, kv, decl)
	why := w.mw.modeWhy
	w.mu.Unlock()
	for _, act := range actions {
		if act == "unload" && model != "" {
			if err := UnloadModel(ep, model); err != "" {
				w.log(fmt.Sprintf("[memwatch] the judge model could not be unloaded (%s); it leaves at its keep_alive", err))
			} else {
				w.log("[memwatch] judge model unloaded: " + why)
			}
		}
	}
	w.publish()
	return actions
}

func (w *Watcher) publish() {
	w.mu.Lock()
	stopped := w.stopped
	w.mu.Unlock()
	if w.Publish == nil || stopped {
		return
	}
	if err := w.Publish(w.Doc()); err != nil {
		w.log("[memwatch] judge_memory not written (the document could not be encoded)")
	}
}

func (w *Watcher) Doc() map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.mw.Doc()
}

// LoadGate takes fresh readings immediately before a load. The last periodic sample may be stale.
func (w *Watcher) LoadGate() (bool, string) {
	now := w.Clock()
	ep := w.endpoint()
	model := w.model()
	loaded, _, why := ModelLoaded(ep, model)
	if loaded != nil && *loaded {
		return true, "the judge model is loaded"
	}
	r := ReadReadings(w.root(), now)
	w.mu.Lock()
	fp, src := w.mw.Footprint()
	need := fp == nil || lowerBound(src)
	w.mu.Unlock()
	var file, kv, decl *int64
	if need {
		file, kv, decl = w.estimate(ep, model)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if loaded != nil && !*loaded && r.ActiveFile != nil {
		w.mw.wRef = r.ActiveFile
	}
	if file != nil {
		w.mw.fileMB = file
	}
	if kv != nil {
		w.mw.kvMB = kv
	}
	if decl != nil {
		w.mw.declaredMB = decl
	}
	g, gwhy := w.mw.GateNow(r, now)
	if loaded == nil {
		g, gwhy = "closed", fmt.Sprintf("the judge engine was not read (%s)", why)
	}
	w.mw.gateState, w.mw.gateWhy = g, gwhy
	return g == "open", gwhy
}

func (w *Watcher) Period() time.Duration { return time.Duration(w.conf.PeriodS * float64(time.Second)) }

// Run publishes one decision per period until cancellation.
func (w *Watcher) Run(ctx context.Context, beat func()) error {
	for {
		if beat != nil {
			beat()
		}
		w.Step()
		select {
		case <-ctx.Done():
			w.mu.Lock()
			w.stopped = true
			w.mu.Unlock()
			return nil
		case <-time.After(w.Period()):
		}
	}
}
