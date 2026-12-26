// Package engine is the miner's client of its inference engine (Ollama): generation, the result
// embedding, the presence probe and the weights blob a commit names (weights.go). Moved from the main
// package at step 0.
package engine

import (
	"crypto/md5"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerule"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// Engine is one inference engine and the model it serves. NumCtx is the context every generation asks for
// (num_ctx), the registry's compute.context_tokens of the model as the serve gate read it
// (internal/models::Verdict.ContextTokens); 0 asks for none, and the engine keeps its own. An Engine is never
// encoded; APIKey is kept out of any JSON encoding all the same.
type Engine struct {
	Name, Endpoint, Model, EmbedMode, EmbedModel string
	APIKey                                       string `json:"-"`
	NumCtx                                       int
	Telemetry                                    *telemetry.Samples `json:"-"`
}

// Load requests the work model with the same context the next generation will use.
func (e *Engine) Load() bool {
	e.checkTuningEngine()
	body, err := GenerationRequest(e.Model, "", 1, e.NumCtx)
	if err != nil {
		return false
	}
	_, status, err := wire.HTTPJSON("POST", strings.TrimRight(e.Endpoint, "/")+"/api/generate", body, nil, max(time.Second, inferenceTimeout()))
	loaded := err == nil && status >= 200 && status < 300
	if loaded {
		e.justLoaded()
	}
	return loaded
}

func inferenceTimeout() time.Duration {
	return time.Duration(config.IntEnv("OLLAMA_TIMEOUT", 600)) * time.Second
}

// Generate asks for a greedy answer to prompt, capped at limit tokens, within bound.
func (e *Engine) Generate(prompt string, limit int, bound time.Duration) (string, int, int, error) {
	return e.generate(prompt, limit, bound, wire.HTTPJSON)
}

func (e *Engine) generate(prompt string, limit int, bound time.Duration, request func(string, string, []byte, map[string]string, time.Duration) ([]byte, int, error)) (string, int, int, error) {
	if e.Name == "mock" {
		out := fmt.Sprintf("[mock:%s] simulated answer to the request (length %d).", wire.Digest([]byte(prompt))[:8], utf8.RuneCountInString(prompt))
		return out, max(1, utf8.RuneCountInString(prompt)/4), max(1, utf8.RuneCountInString(out)/4), nil
	}
	if bound == 0 {
		bound = inferenceTimeout()
	}
	b, err := GenerationRequest(e.Model, prompt, limit, e.NumCtx)
	if err != nil {
		return "", 0, 0, err
	}
	started := time.Now()
	out, status, err := request("POST", strings.TrimRight(e.Endpoint, "/")+"/api/generate", b, nil, bound)
	if err != nil {
		return "", 0, 0, err
	}
	if status >= 400 {
		return "", 0, 0, errors.New("inference engine refused")
	}
	d, err := wire.Parse(out)
	if err != nil {
		return "", 0, 0, err
	}
	answer, err := FinalResponse(d)
	if err != nil {
		return "", 0, 0, err
	}
	inTok, err := wire.PythonInt(d["prompt_eval_count"])
	if err != nil {
		return "", 0, 0, err
	}
	outTok, err := wire.PythonInt(d["eval_count"])
	if err != nil {
		return "", 0, 0, err
	}
	tokens, tOK := wire.UintValue(d["eval_count"])
	nanos, dOK := wire.UintValue(d["eval_duration"])
	if !tOK || !dOK || tokens > 1<<31 || nanos > uint64((24*time.Hour).Nanoseconds()) {
		tokens, nanos = 0, 0
	}
	if read, ok := wire.UintValue(d["prompt_eval_count"]); ok {
		if spent, ok := wire.UintValue(d["prompt_eval_duration"]); ok && spent <= uint64((24*time.Hour).Nanoseconds()) {
			e.noteReading(read, time.Duration(spent), time.Now())
		}
	}
	model, _ := d["model"].(string)
	e.Telemetry.NoteRate(model, tokens, time.Duration(nanos), time.Now())
	e.Telemetry.Add("generation", time.Since(started), int(tokens), time.Duration(nanos))
	if inTok == 0 {
		inTok = max(1, utf8.RuneCountInString(prompt)/4)
	}
	if outTok == 0 {
		outTok = max(1, utf8.RuneCountInString(answer)/4)
	}
	// The engine's speed for the private hardware report (G109, hwsend.NoteSpeed, modea/inference.py's
	// engine_speed.note); a note that fails never fails a job.
	hwsend.NoteSpeed(hwsend.SpeedFile(os.Getenv), e.Model, out, time.Now())
	return answer, inTok, outTok, nil
}

// GenerationRequest builds the deterministic request of the presence probes, of the miner's probes, of the load and of a
// job answered without reasoning (Answer). Every request to the work model carries the same engine options, the
// installed tuning included, so that the engine keeps one runner of the model (Tuning).
func GenerationRequest(model, prompt string, limit, numCtx int) ([]byte, error) {
	return generationBody(model, prompt, limit, numCtx, true)
}

// MeasurementRequest is GenerationRequest without the tuning: the request of the measurement (internal/tune), which
// adds the options of the setting it tries to the miner's own.
func MeasurementRequest(model, prompt string, limit, numCtx int) ([]byte, error) {
	return generationBody(model, prompt, limit, numCtx, false)
}

func generationBody(model, prompt string, limit, numCtx int, tuned bool) ([]byte, error) {
	options := baseOptions(OutputLimit(limit), numCtx)
	if tuned {
		ApplyTuning(options, model, numCtx)
	}
	payload := wire.Object{"model": model, "prompt": prompt, "stream": false, "think": false, "options": options}
	return json.Marshal(payload)
}

// baseOptions are the options every generation of the miner sets: greedy decoding, the output limit and the context.
func baseOptions(tokens, numCtx int) wire.Object {
	options := wire.Object{"temperature": 0.0, "top_k": 1, "seed": 0, "num_predict": tokens}
	if numCtx > 0 {
		options["num_ctx"] = numCtx
	}
	return options
}

// generationOptions are the options of the reasoning request: baseOptions and the tuning of the work model for this
// context (the model is not known here: see Tuning).
func generationOptions(tokens, numCtx int) wire.Object {
	options := baseOptions(tokens, numCtx)
	applyTuning(options, numCtx)
	return options
}

// ErrNoFinalAnswer means the engine returned no usable text.
var ErrNoFinalAnswer = errors.New("inference engine returned no final answer")

// FinalResponse reads the model's final answer from a generation result.
func FinalResponse(d wire.Object) (string, error) {
	answer, ok := d["response"].(string)
	if _, present := d["response"]; !ok && present {
		return "", errors.New("invalid inference response")
	}
	return finalAnswer(answer)
}

// The markers a model's template can leave around the reasoning and the answer. live.go reads the same ones.
const (
	blanks     = " \t\r\n"
	startThink = "<think>"
	endThink   = "</think>"
	channel    = "<|channel|>"
	analysis   = channel + "analysis<|message|>"
	final      = channel + "final<|message|>"
	thenFinal  = "<|end|><|start|>assistant" + final
	endFinal   = "<|return|>"
)

// finalAnswer also handles models whose template leaves reasoning markers in response. It refuses a text that shows nothing.
func finalAnswer(s string) (string, error) {
	leading := strings.TrimLeft(s, blanks)
	switch {
	case strings.HasPrefix(leading, startThink):
		_, rest, closed := strings.Cut(leading, endThink)
		if !closed {
			return "", ErrNoFinalAnswer
		}
		s = rest
	case strings.HasPrefix(leading, analysis), strings.HasPrefix(leading, final):
		rest, found := strings.CutPrefix(leading, final)
		if !found {
			_, rest, found = strings.Cut(leading, thenFinal)
			if !found {
				return "", ErrNoFinalAnswer
			}
		}
		s = strings.TrimSuffix(rest, endFinal)
	}
	if judgerule.Empty(s) || judgerule.Invisible(s) {
		return "", ErrNoFinalAnswer
	}
	return s, nil
}

var words = regexp.MustCompile(`[a-z0-9\x{00e0}\x{00e2}\x{00e4}\x{00e9}\x{00e8}\x{00ea}\x{00eb}\x{00ee}\x{00ef}\x{00f4}\x{00f6}\x{00f9}\x{00fb}\x{00fc}\x{00e7}]+`)

// FeatureEmbed is the hash embedding of the Python reference.
func FeatureEmbed(s string) string {
	// Python expands this capital letter to two code points before tokenizing.
	s = strings.ReplaceAll(s, "\u0130", "i\u0307")
	v := make([]int, 64)
	for _, word := range words.FindAllString(strings.ToLower(s), -1) {
		h := md5.Sum([]byte(word))
		v[binary.BigEndian.Uint32(h[:4])%64]++
	}
	out := make([]string, len(v))
	for i, n := range v {
		out[i] = strconv.Itoa(n)
	}
	return strings.Join(out, ",")
}

// Quantize writes the first 384 components as micro-units, rounded half to even and clipped.
func Quantize(v []float64) (string, error) {
	out := make([]string, min(384, len(v)))
	for i := range out {
		f := v[i] * 1000000
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return "", errors.New("non-finite embedding")
		}
		q := math.RoundToEven(f)
		q = math.Min(1<<20, math.Max(-(1<<20), q))
		out[i] = strconv.FormatInt(int64(q), 10)
	}
	return strings.Join(out, ","), nil
}

var errTooLong = errors.New("embedding context length exceeded")

func (e *Engine) embedChecked(s string) ([]float64, error) {
	if e.EmbedModel == "" {
		return nil, errors.New("DENDRA_EMBED_API_MODEL is required")
	}
	b, _ := json.Marshal(wire.Object{"model": e.EmbedModel, "prompt": s})
	started := time.Now()
	out, status, err := wire.HTTPJSON("POST", strings.TrimRight(e.Endpoint, "/")+"/api/embeddings", b, nil, 120*time.Second)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		lower := strings.ToLower(string(out))
		for _, hint := range []string{"exceeds the context length", "maximum context length", "exceeds the available context size", "input is too large to process"} {
			if strings.Contains(lower, hint) {
				return nil, errTooLong
			}
		}
		return nil, errors.New("embedding engine refused")
	}
	var d struct {
		Embedding []float64 `json:"embedding"`
	}
	if err := json.Unmarshal(out, &d); err != nil {
		return nil, err
	}
	if len(d.Embedding) == 0 {
		return nil, errors.New("no embedding")
	}
	e.Telemetry.Add("embedding", time.Since(started), 0, 0)
	return d.Embedding, nil
}

type piece struct {
	weight int
	vector []float64
}

func splitPoint(s []rune) int {
	mid := len(s) / 2
	for d := 0; d < len(s); d++ {
		for _, j := range []int{mid - d, mid + d} {
			if j > 0 && j < len(s) && strings.ContainsRune(" \t\n\r\v\f", s[j]) {
				return j
			}
		}
	}
	return mid
}

func (e *Engine) pieces(s []rune, budget *int) ([]piece, error) {
	if *budget <= 0 {
		return nil, errors.New("embedding call budget exhausted")
	}
	*budget--
	v, err := e.embedChecked(string(s))
	if err == nil {
		return []piece{{len(s), v}}, nil
	}
	if !errors.Is(err, errTooLong) || len(s) < 2 {
		return nil, err
	}
	j := splitPoint(s)
	a, err := e.pieces(s[:j], budget)
	if err != nil {
		return nil, err
	}
	b, err := e.pieces(s[j:], budget)
	if err != nil {
		return nil, err
	}
	return append(a, b...), nil
}

// Embedding is the result commitment of s.
func (e *Engine) Embedding(s string) (string, error) {
	if e.EmbedMode != "api" && e.EmbedMode != "backend" {
		if e.EmbedMode == "st" {
			return "", errors.New("sentence-transformers is outside this port; select a local engine embedding")
		}
		return FeatureEmbed(s), nil
	}
	budget := 256
	pieces, err := e.pieces([]rune(s), &budget)
	if err != nil {
		return "", err
	}
	if len(pieces) == 1 {
		return Quantize(pieces[0].vector)
	}
	dim := len(pieces[0].vector)
	total := 0
	mean := make([]float64, dim)
	for _, p := range pieces {
		if len(p.vector) != dim {
			return "", errors.New("embedding dimension changed")
		}
		total += p.weight
		for i, v := range p.vector {
			mean[i] += float64(p.weight) * v
		}
	}
	for i := range mean {
		mean[i] /= float64(total)
	}
	return Quantize(mean)
}

// Probe says whether the engine answers and embeds within the presence bound.
func (e *Engine) Probe() bool {
	bound := time.Duration(config.PositiveEnv("DENDRA_PRESENCE_PROBE_S", 120) * float64(time.Second))
	start := time.Now()
	answer, _, _, err := e.Generate("Reply with the single word: ready", 16, bound)
	if err != nil || strings.TrimSpace(answer) == "" || time.Since(start) > bound {
		return false
	}
	v, err := e.Embedding("Reply with the single word: ready")
	return err == nil && v != ""
}

// Weights is the SHA-256 of the weights file of model (ReadWeights), or "" when it is not found.
func (e *Engine) Weights(model string) string {
	state, digest, _ := ReadWeights(e.Endpoint, model)
	if state != WeightsFound {
		return ""
	}
	return digest
}
