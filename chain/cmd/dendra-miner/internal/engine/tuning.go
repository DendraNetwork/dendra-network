package engine

import (
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"os"
	"sync/atomic"
)

// Tuning is the engine options the miner adds to every request it sends to the work model after a measurement on this
// machine (G140, internal/tune): CPU threads and layers on the card. Its aim is speed. What it keeps of the answer is
// checked by the measurement only on its sample: a setting is kept when the greedy answers of a few prompts equal, byte
// for byte and on repeat, the engine's defaults. That is a check on a sample, not a proof that no answer of any
// prompt can differ.
//
// Uniform on purpose. The engine keeps one runner of a model loaded and reloads it when a request names other runner
// options (num_ctx, num_batch, num_gpu, num_thread and the rest of the runner's options: runnerRef.needsReload in
// Ollama's server/sched.go, see docs/chantiers/reglages-kit.md for what is and is not verified). A tuning put on the
// paid inference alone would reload the model at every presence probe and every reference of the judge. So every
// request the miner sends to the work model on the work engine carries it: the load, the paid inference and its
// reasoning, the probes, and the judge's reference generation, token count and redo when the judge runs on that
// engine. The measurement itself (MeasurementRequest) carries none: it sets the options it tries.
//
// The prompt batch (num_batch) is not tuned. The judge counts the tokens of an answer with an embedding on this model,
// and the physical batch bounds what the engine accepts to embed: a batch that differed from one machine to another
// would make the cap rule reach different answers on each judge.
//
// A request takes the tuning when it carries ForContext as its num_ctx and names the model it was measured on. The
// sampling options, the context and the output limit are never touched: a tuning cannot replace one. The judge's own
// model, on its own engine, names another model and takes none.
//
// The reasoning request builds its options with generationOptions, which is given the context only (reason is not
// changed by this chantier), so it checks the context alone; reason is reached from Answer only, which the miner
// calls on the work model alone.
type Tuning struct {
	Model      string // the model the profile was measured on
	ForContext int
	// EngineVersion is the version GET /api/version answered when the profile was measured, as the engine names it
	// (no "ollama-" prefix); when it is set, each load of the model checks it again and drops the tuning on a change.
	EngineVersion string
	NumThread     int  // 0: not set
	NumGPU        *int // nil: not set; 0 puts no layer on the card
}

var tuning atomic.Pointer[Tuning]

// SetTuning installs the tuning of this process, or removes it with nil. A tuning without a model or a context to
// apply to, or with an option out of range, is not installed.
func SetTuning(t *Tuning) {
	if t == nil || t.Model == "" || t.ForContext <= 0 || t.NumThread < 0 || (t.NumGPU != nil && *t.NumGPU < 0) {
		tuning.Store(nil)
		return
	}
	c := *t
	if t.NumGPU != nil {
		n := *t.NumGPU
		c.NumGPU = &n
	}
	tuning.Store(&c)
}

// TuningContext is the context the installed tuning applies to, and whether one is installed.
func TuningContext() (int, bool) {
	t := tuning.Load()
	if t == nil {
		return 0, false
	}
	return t.ForContext, true
}

// applyTuning adds the tuning to the options of a request for this context.
func applyTuning(options map[string]any, numCtx int) {
	t := tuning.Load()
	if t == nil || numCtx <= 0 || numCtx != t.ForContext {
		return
	}
	set := func(k string, v any) {
		if _, taken := options[k]; !taken {
			options[k] = v
		}
	}
	if t.NumThread > 0 {
		set("num_thread", t.NumThread)
	}
	if t.NumGPU != nil {
		set("num_gpu", *t.NumGPU)
	}
}

// ApplyTuning adds the tuning to the options of a request to model at this context: another model takes none. It is
// what every request to the work model builds its options with, the judge's reference engine included (judge_engine.go).
func ApplyTuning(options map[string]any, model string, numCtx int) {
	if t := tuning.Load(); t == nil || t.Model != model {
		return
	}
	applyTuning(options, numCtx)
}

// checkTuningEngine drops the tuning when the engine at the endpoint is no longer the version it was measured on, or
// when its version cannot be read: the safe state is the engine's own defaults. It runs at each load of the work
// model, which is when a runner starts with the options it is given.
func (e *Engine) checkTuningEngine() {
	t := tuning.Load()
	if t == nil || t.EngineVersion == "" || t.Model != e.Model {
		return
	}
	v, err := Version(e.Endpoint)
	if err == nil && v == "ollama-"+t.EngineVersion {
		return
	}
	if tuning.CompareAndSwap(t, nil) {
		fmt.Fprintf(os.Stderr, "tuning dropped: the engine is no longer ollama-%s (measure again with "+hostcmd.Miner("tune --measure")+")\n", t.EngineVersion)
	}
}
