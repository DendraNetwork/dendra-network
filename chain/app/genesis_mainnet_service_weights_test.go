package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The service models' pins (decidedServiceWeights) are the files the kit pulls: the judge pin of judge-model-init
// (DENDRA_JUDGE_PIN: id, engine tag, sha256) and the embedder pin of model-init (DENDRA_EMBED_PIN: engine tag, sha256)
// of deploy/mainnet-miner/docker-compose.yml, under the ids the miner serves them by.

// kitComposeServiceEnv is the text of one variable in the environment of one service of the kit's compose file.
func kitComposeServiceEnv(path, service, name string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("the compose file does not parse: %v", err)
	}
	services, _ := doc["services"].(map[string]any)
	svc, _ := services[service].(map[string]any)
	env, _ := svc["environment"].(map[string]any)
	v, ok := env[name].(string)
	if !ok {
		return "", fmt.Errorf("the service %s has no %s text in its environment", service, name)
	}
	return v, nil
}

// minerSourceConst is the string constant name of a file of cmd/dendra-miner, as written there.
func minerSourceConst(t *testing.T, file, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "cmd", "dendra-miner", file))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s*`+name+`\s*=\s*"([^"]+)"`).FindAllSubmatch(raw, -1)
	if len(m) != 1 {
		t.Fatalf("%s: %d lines %s = \"...\"", file, len(m), name)
	}
	return string(m[0][1])
}

func TestServiceWeightsAreTheKitPins(t *testing.T) {
	path := kitComposePath(t)
	judgeID := minerSourceConst(t, filepath.Join("internal", "judgerole", "gate.go"), "DefaultModel")
	embedID := minerSourceConst(t, "run_verb.go", "deployedEmbedModel")

	jp, err := kitComposeServiceEnv(path, "judge-model-init", "DENDRA_JUDGE_PIN")
	if err != nil {
		t.Fatal(err)
	}
	j := strings.Fields(jp)
	if len(j) != 3 || j[0] != judgeID {
		t.Fatalf("DENDRA_JUDGE_PIN %q is not the id %s, a tag and a sha256", jp, judgeID)
	}
	ep, err := kitComposeServiceEnv(path, "model-init", "DENDRA_EMBED_PIN")
	if err != nil {
		t.Fatal(err)
	}
	e := strings.Fields(ep)
	if len(e) != 2 || e[0] != embedID {
		t.Fatalf("DENDRA_EMBED_PIN %q is not the tag %s and a sha256", ep, embedID)
	}

	want := map[string][2]string{judgeID: {j[1], j[2]}, embedID: {e[0], e[1]}}
	if len(want) != 2 || len(decidedServiceWeights) != len(want) {
		t.Fatalf("decidedServiceWeights pins %d ids, the kit serves %v", len(decidedServiceWeights), want)
	}
	for id, kit := range want {
		w, ok := decidedServiceWeights[id]
		switch {
		case !ok:
			t.Errorf("%s: the kit serves it, decidedServiceWeights does not pin it", id)
		case w.EngineTag != kit[0] || w.Sha256 != kit[1]:
			t.Errorf("%s: pinned tag %s sha256 %s, the kit pulls tag %s sha256 %s", id, w.EngineTag, w.Sha256, kit[0], kit[1])
		}
	}
}

// Each service pin has the registry form the measure and the step-0 line rely on: a sha256, a library repository of
// registry.ollama.ai that is the name of its tag, no Hugging Face fields; each work pin has no registry.
func TestServiceWeightsPinsHaveTheirForm(t *testing.T) {
	for id, w := range decidedServiceWeights {
		name, _, _ := strings.Cut(w.EngineTag, ":")
		if !weightsHex64.MatchString(w.Sha256) || w.Registry != "library/"+name || name == "" ||
			w.HfRepo != "" || w.HfRevision != "" || w.Path != "" {
			t.Errorf("%s: pin %+v", id, w)
		}
		want := "https://registry.ollama.ai/v2/library/" + name + "/blobs/sha256:" + w.Sha256
		if w.source() != want {
			t.Errorf("%s: source %s, not %s", id, w.source(), want)
		}
	}
	for id, w := range decidedModelWeights {
		if w.Registry != "" {
			t.Errorf("%s: a work pin with a registry %s", id, w.Registry)
		}
	}
}

func TestMainnetWeightsPinsAreBothTables(t *testing.T) {
	pins, err := mainnetWeightsPins()
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != len(decidedModelWeights)+len(decidedServiceWeights) {
		t.Fatalf("%d pins", len(pins))
	}
	for _, table := range []map[string]decidedWeights{decidedModelWeights, decidedServiceWeights} {
		for id, w := range table {
			if pins[id] != w {
				t.Errorf("%s: %+v, not %+v", id, pins[id], w)
			}
		}
	}
}

func TestMainnetWeightsPinsRefuseAnIdInBothTables(t *testing.T) {
	saved := decidedServiceWeights
	defer func() { decidedServiceWeights = saved }()
	decidedServiceWeights = map[string]decidedWeights{"text-8gb": saved["nomic-embed-text"]}
	if _, err := mainnetWeightsPins(); err == nil || !strings.Contains(err.Error(), "text-8gb is pinned both") {
		t.Fatalf("got %v", err)
	}
	if _, err := MeasureMainnetWeights("text-8gb", bytes.NewReader([]byte("x"))); err == nil || !strings.Contains(err.Error(), "pinned both") {
		t.Fatalf("measure: got %v", err)
	}
	if _, err := ReadMainnetWeightsMeasures(filepath.Join(t.TempDir(), "m.jsonl"), false); err == nil {
		t.Fatal("read: no error")
	}
	if err := CheckMainnetWeightsAppendable(filepath.Join(t.TempDir(), "m.jsonl"), "text-8gb"); err == nil {
		t.Fatal("appendable: no error")
	}
	if err := AppendMainnetWeightsMeasure(filepath.Join(t.TempDir(), "m.jsonl"), WeightsMeasure{}); err == nil || !strings.Contains(err.Error(), "pinned both") {
		t.Fatalf("append: got %v", err)
	}
}

// The public measure knows the service ids: an id of neither table is refused with both kinds listed, and a judge
// stream that is not its file names the registry blob it should have been.
func TestMeasureMainnetWeightsKnowsTheServiceModels(t *testing.T) {
	_, err := MeasureMainnetWeights("not-a-model", bytes.NewReader([]byte("x")))
	if err == nil || !strings.Contains(err.Error(), "nomic-embed-text") || !strings.Contains(err.Error(), "text-8gb") {
		t.Fatalf("got %v", err)
	}
	_, err = MeasureMainnetWeights("qwen3:30b-a3b-instruct-2507-q4_K_M", bytes.NewReader([]byte("not the judge")))
	want := "https://registry.ollama.ai/v2/library/qwen3/blobs/sha256:78b329e716e7e9775973d392cd132b1f1ff1c8287a992887caeb6fd6c56ba9cc"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v", err)
	}
}

// A service measure goes through the same tree, the same file and the same reader as a work one.
func TestServiceWeightsMeasureIsWrittenAndRead(t *testing.T) {
	data, pins := weightsFixture(t, 5000)
	w := pins["test-model"]
	pins["test-service"] = decidedWeights{Sha256: w.Sha256, EngineTag: "svc", Registry: "library/svc"}
	m, err := measureWeights(pins, "test-service", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "m.jsonl")
	if err := appendWeightsMeasure(pins, path, m); err != nil {
		t.Fatal(err)
	}
	got, err := readWeightsMeasures(pins, path, true)
	if err != nil || len(got) != 1 || got[0] != m || m.SizeBytes != "5000" {
		t.Fatalf("got %v %v, measured %v", got, err, m)
	}
}
