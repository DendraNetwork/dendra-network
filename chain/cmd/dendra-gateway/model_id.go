package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/modelname"
)

// The model a job runs on. The chain refuses an open-job without a model id when its model
// registry is enforced (jobs param enforce_model_registry), and refuses one with a model id
// when it is not (x/jobs/keeper/job_models.go::jobModelsAt). So the gateway reads the param
// before any escrow and acts on it. Under an enforced registry it also reads the work models in
// force (`query modelregistry current-models`, field `work`) and resolves names against that
// list before the escrow: a refusal by the chain would cost a rejected transaction, keep the
// free-tier quota and read to the caller as a retryable 502. The gateway holds no list of its
// own: the list is the chain's answer, kept for paramsTTLS. The chain still has the last word
// (the model must also be active at the job's anchor height, and a model with no server in the
// pool is refused at the freeze); the pool refusal stays a retryable one on purpose.

const maxModelIDLen = modelname.MaxIDLen

// modelsPath is the REST route of `query modelregistry current-models`
// (chain/proto/dendra/modelregistry/v1/query.proto, CurrentModels): no height reads the
// current one.
const modelsPath = "/dendra/modelregistry/v1/current_models"

// maxAcceptedListed bounds the accepted model ids a refusal names.
const maxAcceptedListed = 20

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
// an enforced registry.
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
	active := map[string]bool{}
	needsHistory := false
	if raw, has := doc["work"]; has && raw != nil {
		rows, ok := raw.([]any)
		if !ok {
			return nil, errors.New("`work` is not a list in the current models")
		}
		for _, row := range rows {
			entry, _ := row.(map[string]any)
			model, _ := entry["model"].(map[string]any)
			id, _ := model["id"].(string)
			prev, ok := predecessor(model)
			if !ok || !modelname.ValidID(id) || active[id] {
				return nil, fmt.Errorf("invalid or duplicate current model %q or predecessor %v, check the registry and retry", id, model["replaces"])
			}
			active[id] = true
			info := readModelInfo(id, model)
			info.replaces = prev
			needsHistory = needsHistory || prev != ""
			if c.cfg.workloadGate {
				info.quoteHeight = answerHeight(doc)
			}
			infos = append(infos, info)
		}
	}
	if needsHistory {
		// Without the history the models in force still serve under their own ids. Only a retired name waits
		// for a later reading, and it is told so instead of being called unknown.
		history := c.registryQuery("models", "/dendra/modelregistry/v1/models", nil)
		if err := attachAliases(infos, active, history); err != nil {
			c.logf("[gateway] retired model names are not served now: %v", err)
			for i := range infos {
				infos[i].retiredUnread = true
			}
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
	return c.registryQuery("current-models", modelsPath, []string{"0"})
}

func (c *chainClient) registryQuery(command, path string, args []string) map[string]any {
	var doc map[string]any
	if c.useREST() {
		doc = c.restJSON(path, 60)
	} else {
		argv := dendradArgv([]string{"dendrad", "query", "modelregistry"}, command, args,
			append([]string{"--output", "json"}, nodeFlags(c.cfg)...))
		text, err := runCommand(argv, 60)
		if doc = readObject([]byte(text)); err != nil || doc == nil {
			return nil
		}
	}
	return doc
}

// answerHeight is the `height` of a current-models answer (an int64, written as digits or as a
// number), 0 when it is absent or not one. Every answer of a live chain names a height of 1 or more:
// one without is no reading, as the miner kit reads it too
// (chain/cmd/dendra-miner/internal/models/declare.go::ReadRegistry).
func answerHeight(doc map[string]any) int64 {
	return registryHeight(doc["height"])
}

func registryHeight(value any) int64 {
	n, ok := uintField(value)
	if !ok {
		return 0
	}
	return n
}

func listedModels(engine modelLister) ([]modelInfo, bool, error) {
	enforced, err := engine.registryEnforced()
	if err != nil || !enforced {
		return nil, false, err
	}
	models, err := engine.workModelInfo()
	return models, true, err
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
// the serving model, including when a retired name leads to it. Refuse missing, malformed
// and unknown names and the gateway's own alias. An error is always before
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
	if !modelname.ValidID(model) {
		return nil, &beforeEscrowError{&modelRefusedError{fmt.Sprintf(
			"the model id is not well formed (1 to %d characters, letters, digits and . _ : / -, "+
				"starting with a letter or a digit)", maxModelIDLen)}}
	}
	infos, err := c.workModelInfo()
	if err != nil {
		return nil, &beforeEscrowError{err}
	}
	for _, m := range infos {
		if m.accepts(model) {
			return []string{"--model-id", m.id}, nil
		}
	}
	if retiredUnread(infos) {
		return nil, &beforeEscrowError{errors.New(retiredUnreadMsg(model, infos))}
	}
	return nil, &beforeEscrowError{&modelRefusedError{notAcceptedMessage(model, infoIDs(infos))}}
}

// retiredUnread says that the registry history could not be read with these models: a name that is not in
// force may be a retired one.
func retiredUnread(infos []modelInfo) bool {
	return slices.ContainsFunc(infos, func(m modelInfo) bool { return m.retiredUnread })
}

func retiredUnreadMsg(model string, infos []modelInfo) string {
	return fmt.Sprintf("the retired model names could not be read, so %q cannot be matched now, retry or choose %s", model, strings.Join(infoIDs(infos), ", "))
}

func (m modelInfo) accepts(id string) bool {
	return m.id == id || slices.Contains(m.aliases, id)
}

func predecessor(row map[string]any) (string, bool) {
	raw, present := row["replaces"]
	prev, ok := raw.(string)
	return prev, !present || ok && (prev == "" || modelname.ValidID(prev))
}

// Start at the work models in force. Only the complete registry can tell us
// about a retired intermediate model. It adds nothing unless the whole
// history reads.
func attachAliases(infos []modelInfo, active map[string]bool, history map[string]any) error {
	type link struct {
		prev, kind string
		activated  int64
	}
	links := map[string]link{}
	rows, ok := history["models"].([]any)
	if !ok || len(rows) == 0 {
		return errors.New("no registry history was read, check the models query and retry")
	}
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		id, _ := row["id"].(string)
		kind, _ := row["kind"].(string)
		prev, valid := predecessor(row)
		height, _ := gField(row, "activate_height", "activateHeight")
		at := registryHeight(height)
		if !valid || !modelname.ValidID(id) || links[id].activated != 0 || kind == "" || at == 0 {
			return fmt.Errorf("invalid registry record %q, expected a unique model with a kind, activation height and valid predecessor, check the registry and retry", id)
		}
		links[id] = link{prev, kind, at}
	}
	owner := map[string]int{}
	for i, m := range infos {
		start, ok := links[m.id]
		if !ok || start.prev != m.replaces || start.kind != m.kind || (m.kind != "MODEL_KIND_TEXT" && m.kind != "MODEL_KIND_IMAGE") {
			return fmt.Errorf("registry history disagrees with current model %q, retry with a consistent registry", m.id)
		}
		seen := map[string]bool{m.id: true}
		for id := start.prev; id != ""; id = links[id].prev {
			if seen[id] || len(seen) > 128 || links[id].kind != m.kind {
				return fmt.Errorf("invalid predecessor %q for %q, check for missing records, kind changes, cycles or more than 128 links and retry", id, m.id)
			}
			seen[id] = true
			if active[id] {
				continue
			}
			j, taken := owner[id]
			// Equal activation heights are possible for work models. Break ties by ID.
			prior := infos[j].id
			if !taken || start.activated > links[prior].activated || start.activated == links[prior].activated && m.id < prior {
				owner[id] = i
			}
		}
	}
	for id, i := range owner {
		infos[i].aliases = append(infos[i].aliases, id)
	}
	for _, m := range infos {
		slices.Sort(m.aliases)
	}
	return nil
}
