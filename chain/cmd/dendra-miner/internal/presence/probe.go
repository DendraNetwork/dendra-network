package presence

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Only an answered probe demonstrates that the engine can serve a request.
const (
	Answered   = "answered"
	Silent     = "silent"
	Unmeasured = "unmeasured"
)

const (
	ProbePrompt       = "Reply with the single word: ready"
	ProbeMaxOut       = 16
	ProbeRetry        = 60 * time.Second
	ProbeBoundDefault = 120.0
)

// HeldPrefix starts the reason of a probe the memory guard held back.
const HeldPrefix = "held by the memory guard"

// Reading records the outcome of one test inference.
type Reading struct {
	State, Why string
	Seconds    float64
}

var boundSaid sync.Once

// Bound reports an invalid probe timeout once and uses the default when the value is not positive.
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
			log(fmt.Sprintf("[daemon] DENDRA_PRESENCE_PROBE_S=%q is not a positive number of seconds: the test inference is bounded at %.0f s. Said once.", raw, ProbeBoundDefault))
		}
	})
	return ProbeBoundDefault
}

// Generator asks the engine for one generation and keeps the HTTP status of a refusal, which the
// classification of a probe needs.
type Generator struct {
	Endpoint, Model string
	// Read the current context on each probe to avoid reloading the served model.
	Context func() int
}

// HTTPError is an engine answer of status 400 or more.
type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// Generate uses the served model's settings and preserves refusal status.
func (g Generator) Generate(prompt string, limit int, bound time.Duration) (any, error) {
	numCtx := 0
	if g.Context != nil {
		numCtx = g.Context()
	}
	b, err := engine.GenerationRequest(g.Model, prompt, limit, numCtx)
	if err != nil {
		return nil, err
	}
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
	if _, _, err := engine.TokenCounts(d); err != nil {
		return nil, err
	}
	return engine.FinalResponse(d)
}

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

// ProbeGeneration runs one test inference on the served model.
func ProbeGeneration(g interface {
	Generate(string, int, time.Duration) (any, error)
}, bound float64, clock func() time.Time) Reading {
	t0 := clock()
	out, err := g.Generate(ProbePrompt, ProbeMaxOut, time.Duration(bound*float64(time.Second)))
	secs := round1(clock().Sub(t0).Seconds())
	if err != nil {
		if errors.Is(err, engine.ErrNoFinalAnswer) {
			return Reading{Silent, "the served model returned an empty answer", secs}
		}
		var he *HTTPError
		if errors.As(err, &he) {
			return Reading{Silent, fmt.Sprintf("the engine refused the test request (HTTP %d): the served model is absent or failing", he.Status), secs}
		}
		return Reading{Unmeasured, fmt.Sprintf("no answer within %.0f s (%s)", bound, errorWord(err)), secs}
	}
	if secs > bound {
		return Reading{Unmeasured, fmt.Sprintf("the answer took %.1f s, past the %.0f s bound", secs, bound), secs}
	}
	s, isText := out.(string)
	if !isText || strings.TrimSpace(s) == "" {
		return Reading{Silent, "the served model returned an empty answer", secs}
	}
	return Reading{Answered, "", secs}
}

// Checked treats a missing probe or an unknown state as unmeasured.
func Checked(probe func() Reading) Reading {
	if probe == nil {
		return Reading{Unmeasured, "no test inference was given to this call", 0}
	}
	r := probe()
	if r.State != Answered && r.State != Silent && r.State != Unmeasured {
		return Reading{Unmeasured, fmt.Sprintf("the test inference gave no state (%q)", r.State), 0}
	}
	return r
}

// Serving runs a generation, then one embedding of the probe prompt through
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
