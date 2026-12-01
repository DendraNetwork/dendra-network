package judgeseat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// mib is memwatch.py::_mib: a JSON integer of bytes above zero, in MiB, or nil.
func mib(v any) *int64 {
	n, ok := wholeOf(v)
	if !ok {
		return nil
	}
	return i64(n / (1 << 20))
}

// ModelLoaded is memwatch.py::model_loaded: (loaded, engine size MiB, why). loaded is nil when the engine's
// /api/ps was not read, or no model is named.
func ModelLoaded(endpoint, model string) (*bool, *int64, string) {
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
	yes := true
	return &yes, mib(m["size"]), ""
}

// ModelFileMB is memwatch.py::model_file_mb: the size of the model's file as the engine lists it (/api/tags).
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
	b, status, err := wire.HTTPJSON("POST", Norm(endpoint)+path, body, nil, timeout)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("HTTP %d", status)
	}
	var doc any
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil || dec.More() {
		return nil, errors.New("invalid answer")
	}
	return doc, nil
}

// ModelInfo is memwatch.py::model_info: the engine's metadata of the model (`model_info` of /api/show).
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

// UnloadModel is memwatch.py::unload_model: the engine drops the model once the call in progress, if any,
// is over. "" when the engine took it, else why.
func UnloadModel(endpoint, model string) string {
	_, err := enginePost(endpoint, "/api/generate", map[string]any{"model": model, "prompt": "", "stream": false,
		"keep_alive": 0, "options": map[string]any{}}, 30*time.Second)
	if err != nil {
		return errorWord(err)
	}
	return ""
}

// ReadJudgeState is the judge's state document (modea/heartbeat.py::read on judge_state_path), or nil.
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

// ModelNamed is memwatch.py::judge_model_named: the model the judge resolved, else the kit's names. In one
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

// Watcher is memwatch.py::Watcher, the daemon's memory guard of the judge model, and memwatch_for: it reads
// every period, runs what its MemWatch asks for, and publishes its document (into Memory, for the judge).
type Watcher struct {
	Getenv func(string) string
	// Clock is time.time of the reference, in Unix seconds.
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
	// kvMu guards the context cache read once per model; the engine is read outside mu, as the reference
	// reads it outside its lock.
	kvMu    sync.Mutex
	kvModel string
	kv      *int64
}

// For is miner.py::memwatch_for: the judge's memory guard of this daemon, not started yet, or nil when
// this process has no judge role. The settings are read once; written wrong, they are reported once, the gate
// stays closed and the judge abstains at memory-settings.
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

// Conf is the configuration the guard runs on.
func (w *Watcher) Conf() Settings { return w.conf }

// estimate is Watcher._estimate: the file, the context cache (read once per model) and the declared
// footprint (only while the engine gives no cache).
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

// Step is Watcher.step: one period, read, decide, act, publish. It returns the actions run.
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

// Doc is Watcher.doc.
func (w *Watcher) Doc() map[string]any {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.mw.Doc()
}

// Mode is Watcher.mode.
func (w *Watcher) Mode() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.mw.mode
}

// NoteOOM is Watcher.note_oom: a load this process made ran out of memory.
func (w *Watcher) NoteOOM(who string) {
	w.mu.Lock()
	w.mw.oomOwn++
	w.mw.NoteOOM(w.Clock(), who)
	w.mu.Unlock()
	w.publish()
}

// LoadGate is Watcher.load_gate: the check right before the model may be loaded, on fresh readings, never
// the last period's.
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

// Period is how often Run reads.
func (w *Watcher) Period() time.Duration { return time.Duration(w.conf.PeriodS * float64(time.Second)) }

// Run is Watcher.run: one Step per period until ctx ends; nothing is published after.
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
