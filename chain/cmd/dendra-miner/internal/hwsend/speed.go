package hwsend

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Engine.Generate records speed after each generation. Missing speed stays null and engine_speed explains why.
const (
	SpeedFileEnv     = "DENDRA_ENGINE_SPEED_FILE"
	SpeedFileDefault = "/tmp/dendra-engine-speed.json"
	SpeedMaxAge      = 6 * 3600 // seconds: a speed older than this says nothing of the card as it runs now
)

// NoWriter is why no speed is read when the file does not exist.
const NoWriter = "not read: no speed file; the engine writes it after each generation it answers, and none was noted"

// ReadSpeeds returns {model: words per second} of the speeds noted within SpeedMaxAge.
func ReadSpeeds(path string, now time.Time) Speeds {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return Speeds{Values: map[string]float64{}, Why: NoWriter}
	}
	out := map[string]float64{}
	for model, raw := range readJSON(path) {
		row := wire.Obj(raw)
		n, ok := row["words_per_s"].(json.Number)
		if !ok || !fresh(row["at"], now, SpeedMaxAge) {
			continue
		}
		if w, err := n.Float64(); err == nil && w >= 0 {
			if n == "-0" {
				w = 0
			}
			out[model] = w
		}
	}
	if len(out) == 0 {
		return Speeds{Values: out, Why: "not read: no speed noted within 6 h in the speed file"}
	}
	return Speeds{Values: out}
}
