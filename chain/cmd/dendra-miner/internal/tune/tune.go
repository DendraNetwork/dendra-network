// Package tune measures thread and GPU layer settings against repeated answers at engine defaults.
// Keep the batch size fixed because embedding limits affect how judges count tokens.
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
