// Package tune is the fine tuning of the kit by measurement (G140): the engine options that move speed and not the
// answer (CPU threads, how many layers sit on the card), searched on the machine with a bench that keeps
// the best setting measured, stored as a profile, and applied again only while the machine, the engine, the model and
// its context are the ones it was measured on.
//
// What a setting may never do, and what holds it:
//   - lower the quality of an answer: a candidate whose greedy answer to any bench prompt differs from the engine's
//     own default is refused (Verdict "quality"), as one whose answers differ from one run to the next;
//   - exceed the memory measured: a candidate whose loaded model takes more than the ceiling the caller gives (the
//     memory the card offered before the load) is refused (Verdict "memory"), and no ceiling means no tuning;
//   - be kept on noise: a candidate is kept only if it beats the best so far by Limits.Margin;
//   - fail unsafe: any error, an unreadable, stale or invalid profile gives the zero Settings, the engine's defaults.
//
// The prompt batch (num_batch) is not tuned: the physical batch decides how long an input the engine accepts to embed,
// and the judge counts the tokens of an answer with such an embedding, so a batch that differed from one machine to
// another would make the cap rule reach different answers on each judge (docs/chantiers/reglages-kit.md).
//
// What it does not touch: the context, the slots and the cache type (the registry pins them, they are part of the
// config hash), the sampling options, and the reasoning mode of internal/engine (answer.go::reason). The measurement
// itself, on a real card, is the protocol docs/chantiers/reglages-kit/measurement-protocol.md; this package is what the
// protocol runs and what the benches of this package replace with a fake engine.
package tune

import (
	"errors"
	"fmt"
)

// Bounds of what a setting may ask of the engine: a figure beyond them is a corrupt profile, not a tuning.
const (
	MaxThreads   = 1024
	MaxGPULayers = 1024
)

// Settings are the engine options the tuning moves. The zero value leaves both to the engine.
type Settings struct {
	// NumThread is the CPU threads of the engine's runner; 0 leaves it to the engine.
	NumThread int `json:"num_thread,omitempty"`
	// NumGPU is how many layers the engine puts on the card; nil leaves it to the engine, 0 puts none.
	NumGPU *int `json:"num_gpu,omitempty"`
}

// Validate refuses a setting out of bounds.
func (s Settings) Validate() error {
	switch {
	case s.NumThread < 0 || s.NumThread > MaxThreads:
		return fmt.Errorf("num_thread %d is outside 0..%d", s.NumThread, MaxThreads)
	case s.NumGPU != nil && (*s.NumGPU < 0 || *s.NumGPU > MaxGPULayers):
		return fmt.Errorf("num_gpu %d is outside 0..%d", *s.NumGPU, MaxGPULayers)
	}
	return nil
}

// IsZero reports whether every option is left to the engine.
func (s Settings) IsZero() bool { return s.NumThread == 0 && s.NumGPU == nil }

// Equal reports whether two settings ask the same of the engine.
func (s Settings) Equal(o Settings) bool {
	if s.NumThread != o.NumThread || (s.NumGPU == nil) != (o.NumGPU == nil) {
		return false
	}
	return s.NumGPU == nil || *s.NumGPU == *o.NumGPU
}

// Options are the engine options the setting adds to a request: only the keys it sets.
func (s Settings) Options() map[string]any {
	out := map[string]any{}
	if s.NumThread > 0 {
		out["num_thread"] = s.NumThread
	}
	if s.NumGPU != nil {
		out["num_gpu"] = *s.NumGPU
	}
	return out
}

// String names the setting for a report.
func (s Settings) String() string {
	if s.IsZero() {
		return "engine defaults"
	}
	out := ""
	add := func(k string, v int) {
		if out != "" {
			out += " "
		}
		out += fmt.Sprintf("%s=%d", k, v)
	}
	if s.NumThread > 0 {
		add("num_thread", s.NumThread)
	}
	if s.NumGPU != nil {
		add("num_gpu", *s.NumGPU)
	}
	return out
}

// ErrNoProfile is the answer of a store that holds no profile for the model.
var ErrNoProfile = errors.New("no tuning profile for this model")
