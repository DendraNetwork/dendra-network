package presence

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Probe states (miner.py, PROBE_ANSWERED, PROBE_SILENT, PROBE_UNMEASURED): only the first proves
// anything.
const (
	Answered   = "answered"
	Silent     = "silent"
	Unmeasured = "unmeasured"
)

// ProbePrompt, ProbeMaxOut and ProbeRetry are miner.py's PRESENCE_PROBE_PROMPT, PRESENCE_PROBE_MAX_OUT
// and PRESENCE_PROBE_RETRY_S; ProbeBoundDefault is PRESENCE_PROBE_S_DEFAULT.
const (
	ProbePrompt       = "Reply with the single word: ready"
	ProbeMaxOut       = 16
	ProbeRetry        = 60 * time.Second
	ProbeBoundDefault = 120.0
)

// HeldPrefix starts the reason of a probe the memory guard held back (modea/memwatch.py::PRESENCE_HELD).
const HeldPrefix = "held by the memory guard"

// Reading is one test inference: miner.py::presence_probe's triple.
type Reading struct {
	State, Why string
	Seconds    float64
}

var boundSaid sync.Once

// Bound is miner.py::presence_probe_bound_s: DENDRA_PRESENCE_PROBE_S, a value that is not a positive
// number said once and replaced by the default.
func Bound(log func(string)) float64 {
	raw := strings.TrimSpace(os.Getenv("DENDRA_PRESENCE_PROBE_S"))
	if raw == "" {
		return ProbeBoundDefault
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err == nil && v > 0 && v <= 1e12 {
		return v
	}
	boundSaid.Do(func() {
		if log != nil {
			log(fmt.Sprintf("[daemon] DENDRA_PRESENCE_PROBE_S=%s is not a positive number of seconds: the test inference is bounded at %.0f s. Said once.", pyRepr(raw), ProbeBoundDefault))
		}
	})
	return ProbeBoundDefault
}

// pyRepr is Python's repr() of a plain string.
func pyRepr(s string) string {
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", `\'`) + "'"
}

// Generator asks the engine for one generation and keeps the HTTP status of a refusal, which the
// classification of a probe needs (miner.py::presence_probe reads e.response.status_code).
type Generator struct {
	Endpoint, Model string
	// Context is the context the serve gate set for the model (the engine's NumCtx), read at each call; nil or 0
	// leaves the engine's own. A probe that loaded the model with another context would make the engine load it
	// again for the next served job.
	Context func() int
}

// HTTPError is an engine answer of status 400 or more.
type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// Generate is modea/inference.py::OllamaBackend.generate for the probe: the request of a served job
// (deterministic decoding, the cap floor of 64, the OLLAMA_NUM_PREDICT_MAX ceiling and the context of the gate),
// within bound.
func (g Generator) Generate(prompt string, limit int, bound time.Duration) (any, error) {
	if limit == 0 {
		limit = config.IntEnv("OLLAMA_NUM_PREDICT", 2048)
	}
	limit = min(max(64, limit), config.IntEnv("OLLAMA_NUM_PREDICT_MAX", 8192))
	payload := wire.Object{"model": g.Model, "prompt": prompt, "stream": false,
		"options": wire.Object{"temperature": 0.0, "top_k": 1, "seed": 0, "num_predict": limit}}
	if g.Context != nil {
		if n := g.Context(); n > 0 {
			payload["options"].(wire.Object)["num_ctx"] = n
		}
	}
	b, _ := json.Marshal(payload)
	out, status, err := wire.HTTPJSON("POST", strings.TrimRight(g.Endpoint, "/")+"/api/generate", b, nil, bound)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, &HTTPError{status}
	}
	d, err := wire.Parse(out)
	if err != nil {
		return nil, err
	}
	// The token counts are read as the reference reads them (int(...)); a count that is not one fails the call.
	for _, field := range []string{"prompt_eval_count", "eval_count"} {
		if _, err := wire.PythonInt(d[field]); err != nil {
			return nil, err
		}
	}
	v, ok := d["response"]
	if !ok {
		v = ""
	}
	// Without an output count the reference measures len(response), which fails on a value without a length.
	if n, _ := wire.PythonInt(d["eval_count"]); n == 0 {
		switch v.(type) {
		case string, []any, map[string]any:
		default:
			return nil, errors.New("the answer has no length")
		}
	}
	return v, nil
}

// errorWord names a failure without Python's exception class: the bench compares the state and the words
// around it (README-step-s4.md, normalizations).
func errorWord(err error) string {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var oe *net.OpError
	if errors.As(err, &oe) {
		return "unreachable"
	}
	return "invalid answer"
}

// ProbeGeneration is miner.py::presence_probe: one test inference on the served model.
func ProbeGeneration(g interface {
	Generate(string, int, time.Duration) (any, error)
}, bound float64, clock func() time.Time) Reading {
	t0 := clock()
	out, err := g.Generate(ProbePrompt, ProbeMaxOut, time.Duration(bound*float64(time.Second)))
	secs := round1(clock().Sub(t0).Seconds())
	if err != nil {
		var he *HTTPError
		if errors.As(err, &he) {
			return Reading{Silent, fmt.Sprintf("the engine refused the test request (HTTP %d): the served model is absent or failing", he.Status), secs}
		}
		return Reading{Unmeasured, fmt.Sprintf("no answer within %.0f s (%s)", bound, errorWord(err)), secs}
	}
	if secs > bound {
		return Reading{Unmeasured, fmt.Sprintf("the answer took %s s, past the %.0f s bound", pyFloat(secs), bound), secs}
	}
	s, isText := out.(string)
	if !isText || strings.TrimSpace(s) == "" {
		return Reading{Silent, "the served model returned an empty answer", secs}
	}
	return Reading{Answered, "", secs}
}

// Checked is miner.py::_probe_now: no probe, or a state that is not one of the three, is unmeasured.
func Checked(probe func() Reading) Reading {
	if probe == nil {
		return Reading{Unmeasured, "no test inference was given to this call", 0}
	}
	r := probe()
	if r.State != Answered && r.State != Silent && r.State != Unmeasured {
		return Reading{Unmeasured, fmt.Sprintf("the test inference gave no state (%s)", pyRepr(r.State)), 0}
	}
	return r
}

// Serving is miner.py::serving_probe: the generation, then one embedding of the probe prompt through
// the function a request's answer is embedded with. An engine that answers but cannot embed serves nothing.
func Serving(probe func() Reading, embed func(string) (string, error)) func() Reading {
	return func() Reading {
		r := Checked(probe)
		if r.State != Answered || embed == nil {
			return r
		}
		v, err := embed(ProbePrompt)
		if err != nil {
			return Reading{Silent, "the served model answered, but no embedding could be made (" + errorWord(err) + "): no answer can be committed", r.Seconds}
		}
		if v == "" {
			return Reading{Silent, "the served model answered, but its embedding came back empty", r.Seconds}
		}
		return r
	}
}

// Recorder is miner.py::recorded_probe and engine_answered_since: every test inference leaves its
// time as the engine's latest reading, answered or not.
type Recorder struct {
	Probe                    func() Reading
	Clock                    func() time.Time
	mu                       sync.Mutex
	answeredAt, unansweredAt time.Time
}

// Run runs the probe and keeps its outcome.
func (r *Recorder) Run() Reading {
	got := Checked(r.Probe)
	now := r.now()
	r.mu.Lock()
	if got.State == Answered {
		r.answeredAt = now
	} else {
		r.unansweredAt = now
	}
	r.mu.Unlock()
	return got
}

func (r *Recorder) now() time.Time {
	if r.Clock != nil {
		return r.Clock()
	}
	return time.Now()
}

// AnsweredSince is miner.py::engine_answered_since: the latest reading decides when it is at or
// after t; otherwise one test request is run now. A probe that cannot run is not an answer.
func (r *Recorder) AnsweredSince(t time.Time) bool {
	r.mu.Lock()
	answered, unanswered := !r.answeredAt.IsZero() && !r.answeredAt.Before(t), !r.unansweredAt.IsZero() && !r.unansweredAt.Before(t)
	r.mu.Unlock()
	if answered {
		return true
	}
	if unanswered {
		return false
	}
	return r.Run().State == Answered
}
