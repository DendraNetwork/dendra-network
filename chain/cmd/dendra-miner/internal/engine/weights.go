package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The registry checks the weights file digest. Ollama identifies the blob by that digest in its model file.

// The three states of a weights read.
const (
	WeightsFound      = "found"      // the digest of the blob the FROM line names
	WeightsAbsent     = "absent"     // the engine answered that it does not hold the model, or no model is named
	WeightsUnreadable = "unreadable" // nothing usable was read; the detail says what
)

// ModelRef is a model reference with its tag: an untagged name is the
// engine's `<name>:latest`, the tag being what follows the last ':' after the last '/'.
func ModelRef(name string) string {
	n := strings.TrimSpace(name)
	if n == "" {
		return ""
	}
	parts := strings.Split(n, "/")
	if strings.Contains(parts[len(parts)-1], ":") {
		return n
	}
	return n + ":latest"
}

// weightsBlob is a path to a blob of the engine's store, named by the SHA-256 of its content (`sha256-`
// today, `sha256:` in the stores of older engines), with a Unix or a Windows separator.
var weightsBlob = regexp.MustCompile(`(?:^|[/\\])blobs[/\\]sha256[-:]([0-9a-fA-F]{64})$`)

// ReadWeights trusts the first of several model files only for a model with a projector.
// An adapter changes the effective weights, so a base digest alone cannot identify them.
func ReadWeights(endpoint, model string) (string, string, string) {
	want := ModelRef(model)
	if want == "" {
		return WeightsAbsent, "", "no model is named"
	}
	ep := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if ep == "" {
		return WeightsUnreadable, "", "no engine endpoint is set"
	}
	body, _ := json.Marshal(wire.Object{"model": want})
	b, status, err := wire.HTTPJSON("POST", ep+"/api/show", body, nil, 10*time.Second)
	if err != nil {
		return WeightsUnreadable, "", ep + "/api/show could not be read"
	}
	if status == http.StatusNotFound {
		return WeightsAbsent, "", want + " is not held by " + ep
	}
	if status != http.StatusOK {
		return WeightsUnreadable, "", fmt.Sprintf("%s/api/show answered HTTP %d for %s", ep, status, want)
	}
	d, err := wire.Parse(b)
	if err != nil {
		return WeightsUnreadable, "", ep + "/api/show did not answer a JSON object"
	}
	modelfile, ok := d["modelfile"].(string)
	if !ok {
		return WeightsUnreadable, "", ep + "/api/show carries no modelfile for " + want
	}
	var from []string
	for _, line := range strings.Split(modelfile, "\n") {
		line = strings.TrimSpace(line)
		f := strings.Fields(line)
		if len(f) > 0 && strings.EqualFold(f[0], "ADAPTER") {
			return WeightsUnreadable, "", want + "'s modelfile carries an adapter, which changes the weights served"
		}
		if len(f) > 0 && strings.EqualFold(f[0], "FROM") {
			from = append(from, strings.Trim(strings.TrimSpace(line[len(f[0]):]), `"`))
		}
	}
	if len(from) == 0 {
		return WeightsUnreadable, "", want + "'s modelfile has no FROM line"
	}
	if len(from) > 1 {
		if pi, _ := d["projector_info"].(map[string]any); len(pi) == 0 {
			return WeightsUnreadable, "", fmt.Sprintf("%s's modelfile has %d FROM lines and /api/show names no projector", want, len(from))
		}
	}
	for _, f := range from {
		if weightsBlob.FindStringSubmatch(f) == nil {
			return WeightsUnreadable, "", want + "'s FROM line names no weights blob"
		}
	}
	m := weightsBlob.FindStringSubmatch(from[0])
	return WeightsFound, m[1], want + "'s weights blob, named by " + ep + "/api/show"
}
