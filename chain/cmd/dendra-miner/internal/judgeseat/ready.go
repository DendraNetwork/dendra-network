package judgeseat

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Norm is memwatch.py::_norm: an endpoint without surrounding blanks or a trailing slash.
func Norm(url string) string { return strings.TrimRight(strings.TrimSpace(url), "/") }

// JudgeEndpoint is modea/judge.py::judge_endpoint, normalized: DENDRA_JUDGE_ENDPOINT, then OLLAMA_ENDPOINT,
// then the engine's default address.
func JudgeEndpoint(getenv func(string) string) string {
	ep := getenv("DENDRA_JUDGE_ENDPOINT")
	if ep == "" {
		ep = getenv("OLLAMA_ENDPOINT")
	}
	if ep == "" {
		ep = "http://localhost:11434"
	}
	return Norm(ep)
}

// ModelRef is memwatch.py::model_ref: a model reference with its tag (`name` without a tag is
// `name:latest`); the tag follows the last ':' after the last '/'.
func ModelRef(name string) string {
	n := strings.TrimSpace(name)
	if n == "" {
		return ""
	}
	if strings.Contains(n[strings.LastIndexByte(n, '/')+1:], ":") {
		return n
	}
	return n + ":latest"
}

// listed is memwatch.py::_listed: the row of the engine's model list that names model, or nil.
func listed(doc any, model string) map[string]any {
	want := ModelRef(model)
	d, _ := doc.(map[string]any)
	rows, _ := d["models"].([]any)
	for _, row := range rows {
		m, _ := row.(map[string]any)
		if m == nil || want == "" {
			continue
		}
		name, _ := m["name"].(string)
		alias, _ := m["model"].(string)
		if ModelRef(name) == want || ModelRef(alias) == want {
			return m
		}
	}
	return nil
}

// errorWord names a failed engine call in words where the reference names the exception class.
func errorWord(err error) string {
	var ne net.Error
	switch {
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case strings.HasPrefix(err.Error(), "HTTP "):
		return err.Error()
	case strings.HasPrefix(err.Error(), "invalid answer"):
		return "invalid answer"
	}
	return "unreachable"
}

// engineGet reads one JSON value of the engine, any shape: an answer that is not JSON is an error.
func engineGet(endpoint, path string, timeout time.Duration) (any, error) {
	b, status, err := wire.HTTPJSON("GET", Norm(endpoint)+path, nil, nil, timeout)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("HTTP %d", status)
	}
	var doc any
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil || dec.More() {
		return nil, errors.New("invalid answer")
	}
	return doc, nil
}

// EngineLists is memwatch.py::engine_lists: does the engine hold model (/api/tags)? An error when the engine
// did not answer; no model named is the engine's answer alone.
func EngineLists(endpoint, model string) (bool, error) {
	doc, err := engineGet(endpoint, "/api/tags", 5*time.Second)
	if err != nil {
		return false, err
	}
	if model == "" {
		return true, nil
	}
	return listed(doc, model) != nil, nil
}

// EngineReady is miner.py::judge_engine_ready with no wait, as judge_answer_ready asks it: one reading
// of the judge engine's model list, which loads nothing.
func EngineReady(endpoint, model string) (bool, string) {
	ok, err := EngineLists(endpoint, model)
	if err == nil && ok {
		return true, ""
	}
	why := fmt.Sprintf("the engine does not hold %s", pyStr(model))
	if err != nil {
		why = fmt.Sprintf("the engine did not answer (%s)", errorWord(err))
	}
	return false, why + ", within 0 s"
}

// IsJudgeEngine is memwatch.py::is_judge_engine: does endpoint reach the engine named as the judge's
// (DENDRA_JUDGE_ENDPOINT)? On such a machine the miner serves the judge model on the CPU.
func IsJudgeEngine(endpoint string, getenv func(string) string) bool {
	j := Norm(getenv("DENDRA_JUDGE_ENDPOINT"))
	return j != "" && Norm(endpoint) == j
}

// Gated is miner.py::gated_probe: probe, run only when gate (Watcher.LoadGate) lets the judge model be
// loaded; held back, it is unmeasured and its reason starts with presence.HeldPrefix. A nil gate runs the
// probe as it is. main composes it inside the recorder: recorded_probe(gated_probe(serving_probe(...))).
func Gated(probe func() presence.Reading, gate func() (bool, string)) func() presence.Reading {
	if gate == nil {
		return probe
	}
	return func() presence.Reading {
		if ok, why := gate(); !ok {
			return presence.Reading{State: presence.Unmeasured, Why: presence.HeldPrefix + ": " + why}
		}
		return probe()
	}
}

// AnswerReady is miner.py::judge_answer_ready: can this machine's judge answer an audit now? Three
// readings, in the reference's order: a judge runs and resolved its model (worker), the judge engine answers
// and lists that model (EngineReady), and the memory guard lets that model be used (gate, Watcher.LoadGate).
// named is the model the memory guard reads (Watcher.Model); endpoint the judge engine.
func AnswerReady(gate func() (bool, string), worker func() (string, string), named func() string, endpoint string) (Ready, string) {
	if gate == nil {
		return ReadyUnknown, "no memory guard runs in this process, so whether the judge model may be used is not known"
	}
	model, wwhy := worker()
	if model == "" {
		return ReadyUnknown, fmt.Sprintf("no running judge worker was read with its model (%s)", wwhy)
	}
	if n := named(); n != model {
		shown := "None"
		if n != "" {
			shown = pyStr(n)
		}
		return ReadyUnknown, fmt.Sprintf("the memory guard reads the judge model %s and the running judge worker judges with %s: the guard's answer is not about the worker's model", shown, pyStr(model))
	}
	ep := Norm(endpoint)
	if ok, why := EngineReady(ep, model); !ok {
		return ReadyNo, fmt.Sprintf("the judge engine %s is not ready (%s)", ep, why)
	}
	ok, gwhy := gate()
	if !ok {
		return ReadyNo, fmt.Sprintf("the memory guard holds the judge model back (%s)", gwhy)
	}
	return ReadyYes, fmt.Sprintf("a judge worker runs with %s, the judge engine %s lists it and the memory guard lets it be used (%s)", model, ep, gwhy)
}

// RelayReady reads the same route as an assigned judge. A missing probe key is an answer
// from that route. A gateway error gives no evidence that the route can serve reveals.
func RelayReady(endpoint string) (Ready, string) {
	doc, status := relay.ReadItem(endpoint, "reveal", "judge-readiness")
	switch status {
	case 200:
		// A proxy can serve a generic JSON status page on an unknown route.
		for _, name := range []string{"client_eph_pk", "nonce", "ct"} {
			if field, ok := doc[name].(string); !ok || field == "" {
				return ReadyUnknown, "the relay returned an unrecognized reveal"
			}
		}
		fallthrough
	case 404:
		return ReadyYes, "the relay serves reveal reads"
	case 401, 403:
		return ReadyNo, "the relay refuses reveal reads"
	default:
		return ReadyUnknown, "the relay reveal route could not be read"
	}
}
