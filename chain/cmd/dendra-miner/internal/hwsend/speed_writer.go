package hwsend

import (
	"bytes"
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Record completed generations for ReadSpeeds. A failed measurement or write must never fail a job.

// Keep the median speed of the last SpeedSamples generations for each model.
const SpeedSamples = 20

// The miner and judge share a process. One lock orders their writes to the speed file.
var speedSamples = struct {
	sync.Mutex
	kept map[string][]float64
}{kept: map[string][]float64{}}

// ResetSpeeds forgets the speeds of this process.
func ResetSpeeds() {
	speedSamples.Lock()
	defer speedSamples.Unlock()
	speedSamples.kept = map[string][]float64{}
}

// SpeedFile is the speed file of env: SpeedFileEnv, else SpeedFileDefault.
func SpeedFile(env func(string) string) string {
	if p := env(SpeedFileEnv); p != "" {
		return p
	}
	return SpeedFileDefault
}

// Round the exact binary value to two decimal places, with ties to even.
func roundSpeed(x float64) float64 {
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

// Limit speed history separately for each model.
func NoteSpeed(path, model string, answer []byte, now time.Time) {
	doc := object(answer)
	dur, ok := integer(doc["eval_duration"])
	if !ok || model == "" {
		return
	}
	d, err := strconv.ParseFloat(dur, 64)
	words := len(strings.FieldsFunc(wire.Text(doc["response"]), space))
	if words == 0 || err != nil || d <= 0 {
		return
	}
	speedSamples.Lock()
	defer speedSamples.Unlock()
	kept := append(speedSamples.kept[model], float64(words)/(d/1e9))
	if len(kept) > SpeedSamples {
		kept = kept[len(kept)-SpeedSamples:]
	}
	speedSamples.kept[model] = kept
	sample := struct {
		Speed   json.Number `json:"words_per_s"`
		Samples int         `json:"samples"`
		At      int64       `json:"at"`
	}{decimal(roundSpeed(median(kept))), len(kept), now.Unix()}
	data, err := json.Marshal(sample)
	if err != nil {
		return
	}
	old, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return
	}
	if b := updateSpeeds(old, model, data); b != nil {
		_ = wire.PrivateWrite(path, b)
	}
}

// Keep each model in its first position. Only replace its latest sample.
func updateSpeeds(old []byte, model string, sample json.RawMessage) []byte {
	var names []string
	rows := make(map[string]json.RawMessage)
	dec := json.NewDecoder(bytes.NewReader(old))
	if validText(old) && json.Valid(old) {
		if t, _ := dec.Token(); t == json.Delim('{') {
			for dec.More() {
				key, err := dec.Token()
				var row json.RawMessage
				if err != nil || dec.Decode(&row) != nil {
					return nil
				}
				name := key.(string)
				if _, ok := rows[name]; !ok {
					names = append(names, name)
				}
				rows[name] = row
			}
		}
	}
	if _, ok := rows[model]; !ok {
		names = append(names, model)
	}
	rows[model] = sample
	var b bytes.Buffer
	b.WriteByte('{')
	for i, name := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(encode(name, false))
		b.WriteByte(':')
		b.Write(rows[name])
	}
	b.WriteByte('}')
	return encode(json.RawMessage(b.Bytes()), true)
}
