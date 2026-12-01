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

// The weights a commit names. The chain matches weights_hash against the SHA-256 of a `WEIGHTS` or ADAPTER
// artifact of the model in the registry (x/modelregistry/types/model.go::Model.WeightsMatch, read by
// x/jobs/keeper/job_models.go::commitModelAllowed): the SHA-256 of the weights file itself. Ollama keeps
// that file as a blob named by its own SHA-256, and POST /api/show names it on the FROM line of the
// model's modelfile (`FROM <models>/blobs/sha256-<64 hex>`). The digest /api/tags lists is the SHA-256
// of the Ollama manifest, a file no registry entry describes: a commit that names it is refused once the
// registry is enforced. The daemon's answers (Engine.Weights), the judge's verdicts and the reveal
// markers all read the weights here.

// The three states of a weights read.
const (
	WeightsFound      = "found"      // the digest of the blob the FROM line names
	WeightsAbsent     = "absent"     // the engine answered that it does not hold the model, or no model is named
	WeightsUnreadable = "unreadable" // nothing usable was read; the detail says what
)

// ModelRef is a model reference with its tag (reveal_worker.py::ollama_ref): an untagged name is the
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

// ReadWeights reads the SHA-256 of the weights file of model on the engine at endpoint: (state, digest,
// detail). Found carries the digest the blob is named by; absent and unreadable carry none, and the
// detail says why. Nothing is guessed: a modelfile without a FROM line, or a FROM line that names a model
// or a file instead of a blob, is unreadable. The engine writes the model's FROM line first and a
// projector as a later FROM line, which /api/show names in projector_info: more than one FROM line is read
// only beside a projector_info that is not empty, and the first is the weights. An ADAPTER line changes
// the weights served, and no decided weights cover it: unreadable.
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
