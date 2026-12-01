package selftest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The serve guard: no mining model on the CPU, measured where the model runs (serve_guard.py). It loads the
// served model (an empty prompt loads a model without generating anything) and reads /api/ps, where
// `size_vram` is the part of the loaded model that a GPU holds. Three answers, never two:
//
//	GuardOK          the served model is on a GPU (size_vram > 0, a partial share included), or this is the
//	                 judge role on the CPU (decided without asking the engine anything);
//	GuardRefused     the served model runs on the CPU (size_vram 0) outside the judge role;
//	GuardUnmeasured  the engine did not load the model, or /api/ps could not be read, within the bound.
//
// The codes are serve_guard.py's (OK, `REFUSED`, `UNMEASURED`) and run_verb.go's exitStopped, exitRefused, exitUnproven.
const (
	GuardOK         = 0
	GuardRefused    = 2
	GuardUnmeasured = 3
)

// GuardWait is the bound on reading the engine before the miner starts (serve_guard.py::WAIT_S_DEFAULT): a
// first load of a model from a slow disk fits in it.
const GuardWait = 900 * time.Second

// guardStep is the pause between two readings (serve_guard.py::placement, step_s).
const guardStep = 5 * time.Second

const guardTag = "[serve-guard]"

// Guard is what the serve guard reads. `run` fills it from its settings; GuardFromEnv from the environment
// serve_guard.py reads.
type Guard struct {
	Backend    string
	Endpoint   string
	Model      string
	JudgeOn    bool
	JudgeModel string
	Wait       time.Duration
}

var pyFloatForm = regexp.MustCompile(`^[+-]?(?:(?:(?:[0-9](?:_?[0-9])*)\.(?:[0-9](?:_?[0-9])*)?|\.[0-9](?:_?[0-9])*|[0-9](?:_?[0-9])*)(?:[eE][+-]?[0-9](?:_?[0-9])*)?|(?i:inf|infinity|nan))$`)

// pyFloat is Python's float() of a string, on ASCII digits.
func pyFloat(s string) (float64, bool) {
	s = strings.TrimFunc(s, pySpace)
	if !pyFloatForm.MatchString(s) {
		return 0, false
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(s, "_", ""), 64)
	if err != nil && !math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// GuardWaitFromEnv is serve_guard.py::wait_s: DENDRA_SERVE_GUARD_WAIT_S in seconds; unset, empty, not a
// number, not finite or below 0 is GuardWait. A wait longer than a time.Duration holds (about 292 years) is the
// longest one it holds, MaxDuration: the Python's socket timeout overflows there, so it never answers (a named
// difference).
func GuardWaitFromEnv(env Env) time.Duration {
	raw := env["DENDRA_SERVE_GUARD_WAIT_S"]
	if raw == "" {
		return GuardWait
	}
	v, ok := pyFloat(raw)
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return GuardWait
	}
	return Seconds(v)
}

// MaxDuration is the longest wait a time.Duration holds.
const MaxDuration = time.Duration(math.MaxInt64)

// Seconds is v seconds as a time.Duration, for a v of at least 0 that is not NaN; beyond what a Duration
// holds it is MaxDuration, never a conversion out of range.
func Seconds(v float64) time.Duration {
	ns := v * float64(time.Second)
	if ns >= float64(math.MaxInt64) {
		return MaxDuration
	}
	return time.Duration(ns)
}

// GuardFromEnv reads the guard as serve_guard.py::decide does.
func GuardFromEnv(env Env) Guard {
	backend := env.Or("BACKEND", "ollama")
	return Guard{Backend: backend, Endpoint: env.Get("OLLAMA_ENDPOINT", "http://localhost:11434"),
		Model: env.Get("OLLAMA_MODEL", ""), JudgeOn: env.Get("DENDRA_MINER_JUDGE", "0") == "1",
		JudgeModel: env.Get("DENDRA_JUDGE_MODEL_ID", ""), Wait: GuardWaitFromEnv(env)}
}

// Norm is the name Ollama reports for a model (serve_guard.py::norm): a tag without `:<version>` is `:latest`.
func Norm(model string) string {
	m := strings.TrimFunc(model, pySpace)
	if m == "" {
		return ""
	}
	last := m[strings.LastIndex(m, "/")+1:]
	if strings.Contains(last, ":") {
		return m
	}
	return m + ":latest"
}

// Measure reads where the model runs: (size, size_vram) once loaded, or nil and why.
type Measure func(endpoint, model string, wait time.Duration) (*big.Int, *big.Int, string)

// pyBigInt is a JSON integer literal of any size, never a float literal, a string or a boolean.
func pyBigInt(v any) (*big.Int, bool) {
	n, ok := v.(json.Number)
	if !ok || strings.ContainsAny(string(n), ".eE") {
		return nil, false
	}
	b, ok := new(big.Int).SetString(string(n), 10)
	return b, ok
}

func guardPost(url string, body []byte, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	r.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, wire.MaxHTTPBody))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return httpStatus(resp.StatusCode)
	}
	if len(b) == 0 {
		return nil
	}
	_, err = decodeText(b)
	return err
}

type httpStatus int

func (h httpStatus) Error() string { return fmt.Sprintf("HTTP %d", int(h)) }

func guardGet(url string) (any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, wire.MaxHTTPBody))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, httpStatus(resp.StatusCode)
	}
	if len(b) == 0 {
		return wire.Object{}, nil
	}
	return decodeText(b)
}

// Placement is serve_guard.py::placement: it asks the engine to load model, then reads /api/ps, every
// guardStep until wait has passed.
func Placement(endpoint, model string, wait time.Duration) (*big.Int, *big.Int, string) {
	base := strings.TrimRight(endpoint, "/")
	want := Norm(model)
	deadline := time.Now().Add(wait)
	why := "nothing was asked yet"
	body, _ := json.Marshal(map[string]any{"model": model, "prompt": "", "stream": false})
	for {
		size, vram, w, done := placementOnce(base, want, body, max(5*time.Second, time.Until(deadline)))
		if done {
			return size, vram, w
		}
		why = w
		if time.Now().Add(guardStep).After(deadline) {
			return nil, nil, why
		}
		time.Sleep(guardStep)
	}
}

func placementOnce(base, want string, body []byte, timeout time.Duration) (*big.Int, *big.Int, string, bool) {
	if err := guardPost(base+"/api/generate", body, timeout); err != nil {
		return nil, nil, guardFailure(err), false
	}
	v, err := guardGet(base + "/api/ps")
	if err != nil {
		return nil, nil, guardFailure(err), false
	}
	ps, ok := v.(map[string]any)
	if !ok {
		return nil, nil, "the engine could not be read (AttributeError)", false
	}
	models, ok := ps["models"].([]any)
	if !ok {
		return nil, nil, "/api/ps answered without a list of models", false
	}
	for _, m := range models {
		e, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if want != Norm(pyText(e, "name")) && want != Norm(pyText(e, "model")) {
			continue
		}
		size, ok := pyBigInt(orZero(e, "size"))
		if !ok || size.Sign() <= 0 {
			return nil, nil, "/api/ps lists " + want + " without a positive size", true
		}
		vram, ok := pyBigInt(orZero(e, "size_vram"))
		if !ok || vram.Sign() < 0 {
			return nil, nil, "/api/ps lists " + want + " with a size_vram that is not a count of bytes", true
		}
		return size, vram, "", true
	}
	return nil, nil, want + " is not among the models /api/ps lists as loaded", false
}

// orZero is e.get(key, 0): a field the entry omits reads as the zero of its type (a Go JSON encoder may omit
// a zero size_vram, and that zero is the CPU).
func orZero(e map[string]any, key string) any {
	if v, ok := e[key]; ok {
		return v
	}
	return json.Number("0")
}

// pyText is str(e.get(key, "")).
func pyText(e map[string]any, key string) string {
	v, ok := e[key]
	if !ok {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "None"
	case bool:
		return map[bool]string{true: "True", false: "False"}[x]
	}
	return fmt.Sprint(v)
}

func guardFailure(err error) string {
	if h, ok := err.(httpStatus); ok {
		return fmt.Sprintf("the engine answered HTTP %d", int(h))
	}
	return fmt.Sprintf("the engine could not be read (%T)", err)
}

// Decide is serve_guard.py::decide: GuardOK, GuardRefused or GuardUnmeasured, each said on out.
func (g Guard) Decide(out io.Writer, measure Measure) int {
	say := func(format string, a ...any) { fmt.Fprintf(out, guardTag+" "+format+"\n", a...) }
	if g.Backend != "ollama" {
		say("backend %q: not an inference engine this guard reads; the daemon's backend choice decides it.", g.Backend)
		return GuardOK
	}
	if g.Model == "" {
		say("Not measured: the served model is empty, so no served model can be placed. The miner does not start.")
		return GuardUnmeasured
	}
	if g.JudgeOn && g.JudgeModel != "" && Norm(g.Model) == Norm(g.JudgeModel) {
		say("%s on %s: the judge role on the CPU (the served model is the judge model), the one model the network serves "+
			"on a CPU. Not loaded here: its first load passes the check of the room for it, and the judge waits while the "+
			"machine lacks that room.", g.Model, g.Endpoint)
		return GuardOK
	}
	if measure == nil {
		measure = Placement
	}
	size, vram, why := measure(g.Endpoint, g.Model, g.Wait)
	if size == nil {
		say("Not measured: where %s runs on %s could not be read within %.0f s (%s).", g.Model, g.Endpoint, g.Wait.Seconds(), why)
		say("An unread placement is not a pass: the miner does not start. The container restarts and asks again.")
		return GuardUnmeasured
	}
	if vram.Sign() > 0 {
		share := new(big.Int).Div(new(big.Int).Mul(vram, big.NewInt(100)), size)
		say("%s on %s: %s%% of it held by a GPU (size_vram %s of %s bytes).", g.Model, g.Endpoint, share, vram, size)
		if vram.Cmp(size) < 0 {
			say("Part of the model runs on the CPU: inference is slower than on a card that holds it whole.")
		}
		return GuardOK
	}
	say("SERVE REFUSED: no mining model on the CPU. %s on %s runs entirely on the CPU (size_vram 0), and this is not "+
		"the judge role on the CPU.", g.Model, g.Endpoint)
	say("Either the NVIDIA card is not given to the engine (deploy/join.sh writes the GPU override when Docker reaches the " +
		"card: the NVIDIA container toolkit), or this machine has no usable card: then it joins as a judge " +
		"(deploy/hw_probe.sh --role decides). Re-run deploy/join.sh.")
	return GuardRefused
}
