package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The model a job runs on. The chain refuses an open-job without a model id when its model
// registry is enforced (jobs param enforce_model_registry), and refuses one with a model id
// when it is not (x/jobs/keeper/job_models.go::jobModelsAt). So the gateway reads the param
// before any escrow and acts on it. Under an enforced registry it also reads the work models in
// force (`query modelregistry current-models`, field `work`) and refuses a model outside that
// list before the escrow: a refusal by the chain would cost a rejected transaction, keep the
// free-tier quota and read to the caller as a retryable 502. The gateway holds no list of its
// own: the list is the chain's answer, kept for paramsTTLS. The chain still has the last word
// (the model must also be active at the job's anchor height, and a model with no server in the
// pool is refused at the freeze); the pool refusal stays a retryable one on purpose.

// maxModelIDLen and reModelID repeat x/modelregistry/types/model.go (MaxModelIdLen, modelIdRe):
// the id is checked here so that a malformed value never reaches the argv, and above all never
// starts with "-".
const maxModelIDLen = 128

// modelsPath is the REST route of `query modelregistry current-models`
// (chain/proto/dendra/modelregistry/v1/query.proto, CurrentModels): no height reads the
// current one.
const modelsPath = "/dendra/modelregistry/v1/current_models"

// maxAcceptedListed bounds the accepted model ids a refusal names.
const maxAcceptedListed = 20

var reModelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*$`)

// modelRefusedError is the refusal of the caller's own model: the registry is enforced and the
// model named cannot go to the chain. It travels inside a beforeEscrowError, and its message is
// written for the caller.
type modelRefusedError struct{ msg string }

func (e *modelRefusedError) Error() string { return e.msg }

// modelRefusal reads the refusal of the caller's model out of an error, when it is one.
func modelRefusal(err error) (*modelRefusedError, bool) {
	var before *beforeEscrowError
	if !errors.As(err, &before) {
		return nil, false
	}
	refused, ok := before.error.(*modelRefusedError)
	return refused, ok
}

// needModelMessage is the refusal of a request that names no model, or the gateway's alias, under
// an enforced registry. The Python client holds the same text (client.py::NEED_MODEL_MESSAGE).
const needModelMessage = "the model registry is enforced on this chain: name a registered model id " +
	"(read them with `dendrad query modelregistry current-models`)"

// acceptedSuffix names the models the chain accepts, at most maxAcceptedListed of them. An empty
// list says so: it is the chain's answer, not a missing one.
func acceptedSuffix(ids []string) string {
	if len(ids) == 0 {
		return "; the chain lists no such model now"
	}
	if len(ids) > maxAcceptedListed {
		return fmt.Sprintf("; accepted (%d of %d): %s", maxAcceptedListed, len(ids),
			strings.Join(ids[:maxAcceptedListed], ", "))
	}
	return "; accepted: " + strings.Join(ids, ", ")
}

// notAcceptedMessage is the refusal of a well-formed model that is not a work model in force.
func notAcceptedMessage(model string, ids []string) string {
	return `the model "` + model + `" is not accepted on this chain: only a registered text or image model ` +
		"that is active now can be named" + acceptedSuffix(ids)
}

// workModels reads the ids of the work models in force, from `query modelregistry current-models`
// (REST route modelsPath, else the CLI). A read that fails, an answer that is not an object, a
// `work` that is not a list, or a row without a text model id is an error: never an empty list
// and never a pass. An answer without `work` is an empty list, since proto3 omits an empty
// repeated field. The list is kept for paramsTTLS, a failed read never.
func (c *chainClient) workModels() ([]string, error) {
	rows, err := c.workModelInfo()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.id)
	}
	return ids, nil
}

// workModelInfo is workModels with what the registry says of each model: its kind and its three
// prices (pricing.go::readModelInfo). Same read, same cache, same refusals.
func (c *chainClient) workModelInfo() ([]modelInfo, error) {
	c.mu.Lock()
	if !c.cfg.workloadGate && !c.workAt.IsZero() && time.Since(c.workAt) < paramsTTLS {
		out := append([]modelInfo{}, c.workRows...)
		c.mu.Unlock()
		return out, nil
	}
	c.mu.Unlock()

	doc := c.currentRegistry()
	if doc == nil || answerHeight(doc) < 1 {
		return nil, errors.New("the current models could not be read")
	}
	infos := []modelInfo{}
	if raw, has := doc["work"]; has && raw != nil {
		rows, ok := raw.([]any)
		if !ok {
			return nil, errors.New("`work` is not a list in the current models")
		}
		for _, row := range rows {
			entry, _ := row.(map[string]any)
			model, _ := entry["model"].(map[string]any)
			id, _ := model["id"].(string)
			if id == "" {
				return nil, errors.New("a work model of the current models has no text id")
			}
			info := readModelInfo(id, model)
			if c.cfg.workloadGate {
				info.quoteHeight = answerHeight(doc)
			}
			infos = append(infos, info)
		}
	}
	c.mu.Lock()
	c.workRows = infos
	c.workAt = time.Now()
	c.mu.Unlock()
	return append([]modelInfo{}, infos...), nil
}

// knownWeights are the weights that the registry accepts for a model, as its last read for an opening gave them: nothing is
// read again. A job opened without a registry names no model, and can name the weights of any.
func (c *chainClient) knownWeights(model string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var weights []string
	for _, row := range c.workRows {
		if model == modelID || row.id == model {
			weights = append(weights, row.weights...)
		}
	}
	return weights
}

func (c *chainClient) currentRegistry() map[string]any {
	var doc map[string]any
	if c.useREST() {
		doc = c.restJSON(modelsPath, 60)
	} else {
		argv := dendradArgv([]string{"dendrad", "query", "modelregistry"}, "current-models", []string{"0"},
			append([]string{"--output", "json"}, nodeFlags(c.cfg)...))
		text, err := runCommand(argv, 60)
		if err != nil || json.Unmarshal([]byte(text), &doc) != nil {
			return nil
		}
	}
	return doc
}

// answerHeight is the `height` of a current-models answer (an int64, written as digits or as a
// number), 0 when it is absent or not one. Every answer of a live chain names a height of 1 or more:
// one without is no reading, as the miner kit reads it too
// (chain/cmd/dendra-miner/internal/models/declare.go::ReadRegistry). The Python client holds the
// same rule (client.py::_answer_height).
func answerHeight(doc map[string]any) int64 {
	switch h := doc["height"].(type) {
	case float64:
		if h >= 1 && h < 1<<53 && h == float64(int64(h)) {
			return int64(h)
		}
	case string:
		if n, err := strconv.ParseInt(h, 10, 64); err == nil && h != "" && h[0] != '+' && h[0] != '-' {
			return n
		}
	}
	return 0
}

// advertisedModels is what GET /v1/models announces: the work models in force when the registry
// is enforced, and enforced=false (the gateway's own alias is announced) when it is not. A read
// that fails is an error, never an invented list.
func (c *chainClient) advertisedModels() (ids []string, enforced bool, err error) {
	enforced, err = c.registryEnforced()
	if err != nil || !enforced {
		return nil, false, err
	}
	ids, err = c.workModels()
	if err != nil {
		return nil, true, err
	}
	return ids, true, nil
}

// registryEnforced says whether the chain enforces its model registry. proto3 omits a false
// bool, so readable params without the field read as false; params that could not be read, or a
// field present and not a bool, are an error and never a guessed false.
func (c *chainClient) registryEnforced() (bool, error) {
	p, ok := c.jobsParams()
	if !ok {
		return false, errors.New("the jobs params could not be read")
	}
	value, present := gField(p, "enforce_model_registry", "enforceModelRegistry")
	if !present {
		return false, nil
	}
	enforced, isBool := value.(bool)
	if !isBool {
		return false, errors.New("`enforce_model_registry` is not a bool in the jobs params")
	}
	return enforced, nil
}

// openJobFlags is the flags open-job takes for the model the caller asked for, decided before
// any escrow. Registry not enforced: none, whatever the caller named. Enforced: --model-id and
// the model, an empty model or the gateway's own alias being refused, as is an id the registry
// could not hold and an id that is not among the work models in force. An error is always before
// the escrow; work models that cannot be read are an error that blames no one.
func (c *chainClient) openJobFlags(model string) ([]string, error) {
	enforced, err := c.registryEnforced()
	if err != nil {
		return nil, &beforeEscrowError{err}
	}
	if !enforced {
		return nil, nil
	}
	if model == "" || model == modelID {
		// The refusal does not depend on the list, so an unreadable list only leaves it out.
		msg := needModelMessage
		if work, err := c.workModels(); err == nil {
			msg += acceptedSuffix(work)
		}
		return nil, &beforeEscrowError{&modelRefusedError{msg}}
	}
	if len(model) > maxModelIDLen || !reModelID.MatchString(model) {
		return nil, &beforeEscrowError{&modelRefusedError{fmt.Sprintf(
			"the model id is not well formed (1 to %d characters, letters, digits and . _ : / -, "+
				"starting with a letter or a digit)", maxModelIDLen)}}
	}
	work, err := c.workModels()
	if err != nil {
		return nil, &beforeEscrowError{err}
	}
	for _, id := range work {
		if id == model {
			return []string{"--model-id", model}, nil
		}
	}
	return nil, &beforeEscrowError{&modelRefusedError{notAcceptedMessage(model, work)}}
}
