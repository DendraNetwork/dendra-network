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

// Norm returns an endpoint without surrounding blanks or a trailing slash.
func Norm(url string) string { return strings.TrimRight(strings.TrimSpace(url), "/") }

// JudgeEndpoint normalizes the first available endpoint from DENDRA_JUDGE_ENDPOINT, OLLAMA_ENDPOINT,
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

// ModelRef is a model reference with its tag (`name` without a tag is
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

// listed returns the row of the engine's model list that names model, or nil.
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
	return engineReply(wire.HTTPJSON("GET", Norm(endpoint)+path, nil, nil, timeout))
}

func engineReply(b []byte, status int, err error) (any, error) {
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

// EngineLists returns an error on a failed /api/tags query. Only a valid listing can establish absence.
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

// EngineReady checks the model list once without waiting or loading a model.
func EngineReady(endpoint, model string) (bool, string) {
	ok, err := EngineLists(endpoint, model)
	if err == nil && ok {
		return true, ""
	}
	why := fmt.Sprintf("the engine does not hold %q", model)
	if err != nil {
		why = fmt.Sprintf("the engine did not answer (%s)", errorWord(err))
	}
	return false, why + ", within 0 s"
}

// Gated runs the probe unless the memory guard blocks loading. Record a blocked probe as
// unmeasured with presence.HeldPrefix so it cannot be mistaken for a silent engine.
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

// AnswerReady checks the running task's resolved model, the engine listing and the memory gate in order.
func AnswerReady(gate func() (bool, string), worker func() (string, string), named func() string, endpoint string) (Ready, string) {
	if gate == nil {
		return ReadyUnknown, "no memory guard runs in this process, so whether the judge model may be used is not known"
	}
	model, wwhy := worker()
	if model == "" {
		return ReadyUnknown, fmt.Sprintf("no running judge worker was read with its model (%s)", wwhy)
	}
	if n := named(); n != model {
		return ReadyUnknown, fmt.Sprintf("the memory guard reads judge model %q and the worker uses %q", n, model)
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
