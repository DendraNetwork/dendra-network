package hwsend

import (
	"errors"
	"io/fs"
	"math/big"
	"os"
	"time"
)

// The engine's speed (modea/engine_speed.py). Its writer is NoteSpeed (speed_writer.go, engine_speed.py::note),
// which the Go engine calls after each generation (internal/engine/engine.go::Engine.Generate), as the Python
// inference path calls engine_speed.py::note (modea/inference.py::OllamaBackend.generate). A model with no speed
// read has words_per_s null, the value hw_sender.py sends for a speed it did not read, and the round says why in
// its result (engine_speed). No speed is ever estimated here.
const (
	SpeedFileEnv     = "DENDRA_ENGINE_SPEED_FILE"
	SpeedFileDefault = "/tmp/dendra-engine-speed.json"
	SpeedMaxAge      = 6 * 3600 // seconds: a speed older than this says nothing of the card as it runs now
)

// NoWriter is why no speed is read when the file does not exist.
const NoWriter = "not read: no speed file; the engine writes it after each generation it answers, and none was noted"

// ReadSpeeds is engine_speed.py::read: {model: words per second} of the speeds noted within SpeedMaxAge.
func ReadSpeeds(path string, now time.Time) Speeds {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return Speeds{Values: map[string]float64{}, Why: NoWriter}
	}
	out := map[string]float64{}
	doc, _ := readJSON(path).(*Object)
	for _, model := range doc.Keys() {
		v, isObject := doc.Get(model).(*Object)
		if !isObject {
			continue
		}
		at, isInt := intValue(v.Get("at"))
		if !isInt || !fresh(at, now, SpeedMaxAge) {
			continue
		}
		switch w := v.Get("words_per_s").(type) {
		case float64:
			if w >= 0 {
				out[model] = w
			}
		case *big.Int:
			if w.Sign() >= 0 {
				out[model], _ = new(big.Float).SetInt(w).Float64()
			}
		}
	}
	if len(out) == 0 {
		return Speeds{Values: out, Why: "not read: no speed noted within 6 h in the speed file"}
	}
	return Speeds{Values: out}
}
