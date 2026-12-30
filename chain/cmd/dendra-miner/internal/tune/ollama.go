package tune

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Request is the HTTP exchange of the runner: the engine client's own (wire.HTTPJSON), or a bench's.
type Request func(method, url string, body []byte, headers map[string]string, timeout time.Duration) ([]byte, int, error)

// OllamaRunner adds the candidate options to the miner's greedy generation request.
type OllamaRunner struct {
	Endpoint string
	Model    string
	NumCtx   int           // the context the registry pins, as the serve gate reads it
	Limit    int           // tokens an answer may take; 0 asks for AnswerTokens
	Timeout  time.Duration // per call; 0 asks for ten minutes
	Do       Request       // nil: wire.HTTPJSON
	CardOnly bool          // the kit needs a complete answer and a model fully on the card
}

func (o OllamaRunner) do() Request {
	if o.Do != nil {
		return o.Do
	}
	return wire.HTTPJSON
}

func (o OllamaRunner) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return 10 * time.Minute
}

// Body is the request of one call: the miner's own, with the setting's options added. The sampling options and the
// context are the miner's; a setting never replaces one of them.
func (o OllamaRunner) Body(s Settings, prompt string) ([]byte, error) {
	limit := o.Limit
	if limit <= 0 {
		limit = AnswerTokens
	}
	base, err := engine.MeasurementRequest(o.Model, prompt, limit, o.NumCtx)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(base, &payload); err != nil {
		return nil, err
	}
	options, _ := payload["options"].(map[string]any)
	if options == nil {
		return nil, errors.New("the engine client's request carries no options")
	}
	for k, v := range s.Options() {
		if _, taken := options[k]; taken {
			return nil, fmt.Errorf("the option %s is the miner's own and is not tuned", k)
		}
		options[k] = v
	}
	return json.Marshal(payload)
}

func (o OllamaRunner) Run(s Settings, prompt string) (Sample, error) {
	body, err := o.Body(s, prompt)
	if err != nil {
		return Sample{}, err
	}
	base := strings.TrimRight(o.Endpoint, "/")
	raw, status, err := o.do()("POST", base+"/api/generate", body, nil, o.timeout())
	if err != nil {
		return Sample{}, err
	}
	if status < 200 || status >= 300 {
		return Sample{}, fmt.Errorf("the engine answered %d", status)
	}
	d, err := wire.Parse(raw)
	if err != nil {
		return Sample{}, err
	}
	answer, err := engine.FinalResponse(d)
	if err != nil {
		return Sample{}, err
	}
	if o.CardOnly {
		if d["done"] != true {
			return Sample{}, errors.New("incomplete generation")
		}
		answer = d["response"].(string)
	}
	tokens, tOK := wire.UintValue(d["eval_count"])
	nanos, dOK := wire.UintValue(d["eval_duration"])
	if !tOK || !dOK || tokens == 0 || nanos == 0 || tokens > 1<<31 || nanos > uint64(24*time.Hour) {
		return Sample{}, errors.New("the engine reported no generation speed")
	}
	peak, err := o.LoadedMB()
	if err != nil {
		return Sample{}, err
	}
	return Sample{Output: answer, Tokens: int(tokens), Words: len(strings.Fields(answer)),
		Duration: time.Duration(nanos), PeakMB: peak}, nil
}

// LoadedMB is what the engine says the loaded model takes (/api/ps): the part on the card when there is one, else the
// whole. A model the engine does not list is an error, never a zero.
func (o OllamaRunner) LoadedMB() (uint64, error) {
	base := strings.TrimRight(o.Endpoint, "/")
	raw, status, err := o.do()("GET", base+"/api/ps", nil, nil, o.timeout())
	if err != nil {
		return 0, err
	}
	if status < 200 || status >= 300 {
		return 0, fmt.Errorf("the engine answered %d to its memory report", status)
	}
	d, err := wire.Parse(raw)
	if err != nil {
		return 0, err
	}
	list, _ := d["models"].([]any)
	for _, x := range list {
		m, _ := x.(map[string]any)
		name, _ := m["name"].(string)
		model, _ := m["model"].(string)
		if engine.ModelRef(name) != engine.ModelRef(o.Model) && engine.ModelRef(model) != engine.ModelRef(o.Model) {
			continue
		}
		vram, _ := wire.UintValue(m["size_vram"])
		size, _ := wire.UintValue(m["size"])
		if o.CardOnly && (vram == 0 || vram != size || vram > 1<<44) {
			return 0, fmt.Errorf("the card holds %d of %d bytes, expected the full model", vram, size)
		}
		n := vram
		if n == 0 {
			n = size
		}
		if n == 0 {
			return 0, errors.New("the engine reports no size for the loaded model")
		}
		return (n + (1 << 20) - 1) >> 20, nil
	}
	return 0, errors.New("the engine does not list the model as loaded")
}
