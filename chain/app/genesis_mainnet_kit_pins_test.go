package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The weights the miner kit pulls for the mainnet against the weights decided for its genesis.
// The work models of the genesis registry carry neutral ids (text-8gb ... text-48gb) that no engine library publishes.
// The service model-init of deploy/mainnet-miner/docker-compose.yml learns, for the id the settings file names, the
// engine tag of its decided file and the sha256 of that file from one line of its DENDRA_MODEL_PINS (id, engine tag,
// sha256 of the model layer): it pulls the tag, refuses a model layer of another sha256, then copies the model under
// the id. A pin that is not decidedModelWeights's pulls a file the chain did not decide.
//
// The pins are held here, in the package of decidedModelWeights, rather than beside the miner: the table is the
// package's own, unexported, and a copy of it in the miner's tests would be a second source to drift.
//
// Per decided id: its engine tag and its sha256, each equal, different, or not measured (no pin line for the id).
// Once: no pin line for an id the genesis does not decide, no id pinned twice, each line an id, a tag and 64 lowercase
// hex digits. Every gap is red, a not measured as much as a different, and says which.
//
// What it does not measure: that the tag names that file on the engine's library today (a network reading of
// registry.ollama.ai, made the day a pin is written), nor that the shell of model-init applies the pins: that is
// cmd/dendra-miner/model_init_compose_test.go, which runs the shipped command against a fake engine.

// kitPinsEnv is the variable of model-init that holds the pins.
const kitPinsEnv = "DENDRA_MODEL_PINS"

var kitPinSha = regexp.MustCompile(`^[0-9a-f]{64}$`)

// kitComposePath is the shipped compose file of the mainnet kit, or DENDRA_KIT_COMPOSE (a mutated copy, for the
// sabotage of this case).
func kitComposePath(t *testing.T) string {
	if p := os.Getenv("DENDRA_KIT_COMPOSE"); p != "" {
		return p
	}
	p := filepath.Join("..", "..", "deploy", "mainnet-miner", "docker-compose.yml")
	if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
		t.Skipf("%s is not in this tree: no kit to hold to the genesis", p)
	}
	return p
}

// kitComposePins is the text of DENDRA_MODEL_PINS in the environment of model-init, or why it could not be read.
func kitComposePins(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("the compose file does not parse: %v", err)
	}
	services, _ := doc["services"].(map[string]any)
	svc, _ := services["model-init"].(map[string]any)
	if svc == nil {
		return "", errors.New("the compose file has no service model-init")
	}
	env, ok := svc["environment"].(map[string]any)
	if !ok {
		return "", errors.New("model-init has no environment written as a map")
	}
	pins, ok := env[kitPinsEnv].(string)
	if !ok {
		return "", fmt.Errorf("model-init's environment has no %s text", kitPinsEnv)
	}
	return pins, nil
}

func TestKitComposePinsTheDecidedWeights(t *testing.T) {
	path := kitComposePath(t)
	var verdicts []kitVerdict
	add := func(what, answer, format string, args ...any) {
		verdicts = append(verdicts, kitVerdict{what, answer, fmt.Sprintf(format, args...)})
	}
	defer func() {
		var bad []string
		n := map[string]int{}
		for _, v := range verdicts {
			t.Logf("%-12s %-26s %s", v.answer, v.what, v.detail)
			n[v.answer]++
			if v.answer != "equal" {
				bad = append(bad, fmt.Sprintf("%s: %s (%s)", v.what, v.answer, v.detail))
			}
		}
		t.Logf("KIT_PINS_SUMMARY equal=%d different=%d not_measured=%d", n["equal"], n["different"], n["not measured"])
		if len(bad) > 0 {
			t.Errorf("the pins of model-init (%s) are not the decided weights, %d gaps:\n  %s", path, len(bad), strings.Join(bad, "\n  "))
		}
	}()

	ids := make([]string, 0, len(decidedModelWeights))
	for id := range decidedModelWeights {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	text, err := kitComposePins(path)
	if err != nil {
		for _, id := range ids {
			add(id, "not measured", "%v", err)
		}
		return
	}
	type pin struct{ tag, sha string }
	pins := map[string]pin{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
			continue
		case len(f) != 3:
			add("pin line", "different", "%q is not an id, an engine tag and a sha256", line)
			continue
		case !kitPinSha.MatchString(f[2]):
			add("pin "+f[0], "different", "%q is not 64 lowercase hex digits", f[2])
		}
		if _, dup := pins[f[0]]; dup {
			add("pin "+f[0], "different", "the id is pinned on two lines")
			continue
		}
		pins[f[0]] = pin{f[1], f[2]}
		if _, decided := decidedModelWeights[f[0]]; !decided {
			add("pin "+f[0], "different", "the id is not a decided work model of the genesis: a pin in excess")
		}
	}
	for _, id := range ids {
		w := decidedModelWeights[id]
		p, ok := pins[id]
		if !ok {
			add(id+" tag", "not measured", "model-init pins nothing for this id")
			add(id+" sha256", "not measured", "model-init pins nothing for this id")
			continue
		}
		for _, c := range []struct{ what, got, want string }{
			{id + " tag", p.tag, w.EngineTag},
			{id + " sha256", p.sha, w.Sha256},
		} {
			if c.got == c.want {
				add(c.what, "equal", "%s", c.got)
			} else {
				add(c.what, "different", "the kit pins %s, the genesis decides %s", c.got, c.want)
			}
		}
	}
}
