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
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Check placement on the running engine. An unreadable load cannot establish that the model is on the CPU.
const (
	GuardOK         = 0
	GuardRefused    = 2
	GuardUnmeasured = 3
)

// GuardWait is the bound on reading the engine before the miner starts: a
// first load of a model from a slow disk fits in it.
const GuardWait = 900 * time.Second

const guardStep = 5 * time.Second

const guardTag = "[serve-guard]"

// Guard holds settings supplied by run or read from the environment by GuardFromEnv.
type Guard struct {
	Backend    string
	Endpoint   string
	Model      string
	JudgeOn    bool
	JudgeModel string
	Wait       time.Duration
	NumCtx     int
}

// GuardWaitFromEnv bounds how long startup can wait for placement.
func GuardWaitFromEnv(env Env) time.Duration {
	raw := strings.TrimSpace(env["DENDRA_SERVE_GUARD_WAIT_S"])
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || strings.ContainsAny(raw, "xX") || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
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

func GuardFromEnv(env Env) Guard {
	backend := env.Or("BACKEND", "ollama")
	return Guard{Backend: backend, Endpoint: env.Get("OLLAMA_ENDPOINT", "http://localhost:11434"),
		Model: env.Get("OLLAMA_MODEL", ""), JudgeOn: env.Get("DENDRA_MINER_JUDGE", "0") == "1",
		JudgeModel: env.Get("DENDRA_JUDGE_MODEL_ID", ""), Wait: GuardWaitFromEnv(env)}
}

// Norm is the name Ollama reports for a model: a tag without `:<version>` is `:latest`.
func Norm(model string) string {
	m := strings.TrimSpace(model)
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

// modelBytes reads an integer byte count. The engine can omit zero bytes of GPU memory.
func modelBytes(model wire.Object, key string) (*big.Int, bool) {
	raw, present := model[key]
	if !present && key == "size_vram" {
		return new(big.Int), true
	}
	n, ok := raw.(json.Number)
	if !ok {
		return nil, false
	}
	return new(big.Int).SetString(n.String(), 10)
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

func (g Guard) placement(endpoint, model string, wait time.Duration) (*big.Int, *big.Int, string) {
	base := strings.TrimRight(endpoint, "/")
	want := Norm(model)
	deadline := time.Now().Add(wait)
	why := "nothing was asked yet"
	request := map[string]any{"model": model, "prompt": "", "stream": false}
	if g.NumCtx > 0 {
		request["options"] = map[string]int{"num_ctx": g.NumCtx}
	}
	body, _ := json.Marshal(request)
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
		return nil, nil, "/api/ps did not return an object", false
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
		if want == "" || want != Norm(wire.Text(e["name"])) && want != Norm(wire.Text(e["model"])) {
			continue
		}
		size, ok := modelBytes(e, "size")
		if !ok || size.Sign() <= 0 {
			return nil, nil, "/api/ps lists " + want + " without a positive size", true
		}
		vram, ok := modelBytes(e, "size_vram")
		if !ok || vram.Sign() < 0 {
			return nil, nil, "/api/ps lists " + want + " with a size_vram that is not a count of bytes", true
		}
		return size, vram, "", true
	}
	return nil, nil, want + " is not among the models /api/ps lists as loaded", false
}

func guardFailure(err error) string {
	if h, ok := err.(httpStatus); ok {
		return fmt.Sprintf("the engine answered HTTP %d", int(h))
	}
	return fmt.Sprintf("the engine could not be read (%T)", err)
}

// Decide returns GuardOK, GuardRefused or GuardUnmeasured, each said on out.
func (g Guard) Decide(out io.Writer, measure Measure) int {
	say := func(format string, a ...any) { fmt.Fprintf(out, guardTag+" "+format+"\n", a...) }
	if g.Backend != "ollama" {
		say("backend %q: not an inference engine this guard reads; the daemon's backend choice decides it.", g.Backend)
		return GuardOK
	}
	if Norm(g.Model) == "" {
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
		measure = g.placement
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
	say("Check that Docker gives the engine access to the NVIDIA card. Review the hardware and judge settings with " + hostcmd.Reinstall("") + ".")
	return GuardRefused
}
