package engine

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// ollamaVersion is the form of a version GET /api/version answers, which the engine name of a registry compute
// configuration carries after "ollama-" (x/modelregistry/types/model.go::engineRe holds the whole name).
var ollamaVersion = regexp.MustCompile(`^[0-9][0-9a-z.+-]{0,24}$`)

// Version is the engine's name as a registry compute configuration writes it: "ollama-" and the version the
// engine at endpoint answers on GET /api/version. An answer without a readable version is an error.
func Version(endpoint string) (string, error) {
	ep := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if ep == "" {
		return "", errors.New("no engine endpoint is set")
	}
	b, status, err := wire.HTTPJSON("GET", ep+"/api/version", nil, nil, 10*time.Second)
	if err != nil {
		return "", fmt.Errorf("%s/api/version did not answer", ep)
	}
	if status != 200 {
		return "", fmt.Errorf("%s/api/version answered HTTP %d", ep, status)
	}
	d, err := wire.Parse(b)
	if err != nil {
		return "", fmt.Errorf("%s/api/version did not answer a JSON object", ep)
	}
	v, ok := d["version"].(string)
	if !ok || !ollamaVersion.MatchString(v) {
		return "", fmt.Errorf("%s/api/version answered no version this kit reads", ep)
	}
	return "ollama-" + v, nil
}
