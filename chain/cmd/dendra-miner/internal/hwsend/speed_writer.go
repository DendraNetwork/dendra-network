package hwsend

import (
	"math"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// The writer of the engine's speed (G109), modea/engine_speed.py::note in Go: internal/engine notes each
// generation the engine answers, and ReadSpeeds reads the file back for the hardware report. Nothing here may fail
// a job: a note that cannot be made or written is dropped, as the Python caller drops it.

// SpeedSamples is engine_speed.py::`SAMPLES`: the median of the last SpeedSamples generations of a model is kept.
const SpeedSamples = 20

// speedSamples holds the speeds of this process, by model; the miner and the judge share one process here, where
// the Python reference had one per worker, so one lock orders their writes of the file.
var speedSamples = struct {
	sync.Mutex
	kept map[string][]float64
}{kept: map[string][]float64{}}

// ResetSpeeds forgets the speeds of this process (engine_speed.py::reset).
func ResetSpeeds() {
	speedSamples.Lock()
	defer speedSamples.Unlock()
	speedSamples.kept = map[string][]float64{}
}

// SpeedFile is the speed file of env: SpeedFileEnv, else SpeedFileDefault (engine_speed.py::_path).
func SpeedFile(env func(string) string) string {
	if p := env(SpeedFileEnv); p != "" {
		return p
	}
	return SpeedFileDefault
}

var jsonInt = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

// pyWords is len(str.split()) of Python: the whitespace of str.isspace, which is Go's unicode.IsSpace and the
// four separators U+001C to U+001F.
func pyWords(s string) int {
	return len(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }))
}

// pyRound2 is Python's round(x, 2): the double nearest to x rounded to two decimals, ties to even on the exact
// binary value, as strconv rounds it.
func pyRound2(x float64) float64 {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', 2, 64), 64)
	return f
}

func median(v []float64) float64 {
	s := append([]float64{}, v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// NoteSpeed is engine_speed.py::note: answer is the engine's /api/generate answer as it came (r.json()), its words
// those of its response, its time eval_duration (nanoseconds, a JSON integer above zero). The median of the model's
// last SpeedSamples speeds is written to path with the samples and the second of now, beside what the file already
// holds; the file is replaced whole (a temporary file in its directory, then a rename), readable by its owner only.
func NoteSpeed(path, model string, answer []byte, now time.Time) {
	v, err := Loads(string(answer))
	doc, isObject := v.(*Object)
	if err != nil || !isObject || model == "" {
		return
	}
	words := 0
	if r := doc.Get("response"); truthy(r) {
		words = pyWords(PyStr(r))
	}
	dur, isInt := doc.Get("eval_duration").(*big.Int)
	if words <= 0 || !isInt || dur.Sign() <= 0 || !jsonInt.MatchString(dur.String()) {
		return
	}
	// Python's int / float: the integer rounded to a double first; one beyond the doubles raises, and no note is made.
	d, _ := new(big.Float).SetInt(dur).Float64()
	if math.IsInf(d, 0) {
		return
	}
	speedSamples.Lock()
	defer speedSamples.Unlock()
	kept := append(speedSamples.kept[model], float64(words)/(d/1e9))
	if len(kept) > SpeedSamples {
		kept = kept[len(kept)-SpeedSamples:]
	}
	speedSamples.kept[model] = kept
	current, isObject := readJSON(path).(*Object)
	if !isObject {
		current = &Object{}
	}
	current.set(model, NewObject("words_per_s", pyRound2(median(kept)), "samples", len(kept), "at", now.Unix()))
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".dendra-speed.*.tmp")
	if err != nil {
		return
	}
	tmp := f.Name()
	_, werr := f.WriteString(Dumps(current, ", ", ": "))
	cerr := f.Close()
	if werr != nil || cerr != nil || os.Rename(tmp, path) != nil {
		_ = os.Remove(tmp)
	}
}
