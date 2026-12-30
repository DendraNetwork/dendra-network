package engine

import (
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"os"
	"sync/atomic"
)

// Tuning applies the same measured options to all work requests so probes cannot force a model reload.
// Matching repeat answers on the sample does not guarantee identical answers on other prompts.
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

// ApplyTuning adds measured options only for the matching model and context.
func ApplyTuning(options map[string]any, model string, numCtx int) {
	if t := tuning.Load(); t == nil || t.Model != model {
		return
	}
	applyTuning(options, numCtx)
}

// Drop the measured settings when the engine changes.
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
