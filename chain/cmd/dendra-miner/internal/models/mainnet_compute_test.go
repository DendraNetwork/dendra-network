package models

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/DendraNetwork/dendra-network/chain/app"
	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The compute configuration of the mainnet genesis records, held three ways: what the kit's compose file launches
// (deploy/mainnet-miner/docker-compose.yml: the engines' settings and the same settings given to the miner), what the
// genesis records carry (app.DecidedMainnetCompute), and what the miner's serve gate computes from the first for the
// second (Gate.configuration, the config_hash a commit sends, which x/jobs/keeper/job_models.go compares with
// model.Compute.Digest()). A record the kit cannot serve as launched would leave every machine unable to commit.

// mainnetCompose is the kit's compose file, parsed.
func mainnetCompose(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "deploy", "mainnet-miner", "docker-compose.yml"))
	if err != nil {
		t.Fatalf("the kit's compose file: %v", err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func mainnetService(t *testing.T, doc map[string]any, name string) (image string, env map[string]string) {
	t.Helper()
	services, _ := doc["services"].(map[string]any)
	svc, _ := services[name].(map[string]any)
	image, _ = svc["image"].(string)
	raw, ok := svc["environment"].(map[string]any)
	if !ok || image == "" {
		t.Fatalf("the service %s has no image or no environment written as a map", name)
	}
	env = map[string]string{}
	for k, v := range raw {
		s, ok := v.(string)
		if !ok {
			t.Fatalf("%s: %s is not a text", name, k)
		}
		env[k] = s
	}
	return image, env
}

// defaultOf is the default of a "${VAR:-default}" value, or the value itself.
func defaultOf(v string) string {
	if m := regexp.MustCompile(`\A\$\{[A-Z_]+:-([^}]*)\}\z`).FindStringSubmatch(v); m != nil {
		return m[1]
	}
	return v
}

// mainnetGate is the serve gate of the kit's miner as the compose file launches it: its environment's defaults, the
// work engine at the service ollama and the judge's at ollama-cpu, each answering the version of its image.
func mainnetGate(t *testing.T, doc map[string]any, override map[string]string) *Gate {
	t.Helper()
	_, miner := mainnetService(t, doc, "miner")
	endpoints := map[string]string{"http://ollama:11434": "ollama", "http://ollama-cpu:11434": "ollama-cpu"}
	g := GateFromEnv(func(k string) string {
		if v, ok := override[k]; ok {
			return v
		}
		switch k {
		case "OLLAMA_ENDPOINT":
			return "http://ollama:11434"
		case "DENDRA_JUDGE_ENDPOINT":
			return "http://ollama-cpu:11434"
		}
		return defaultOf(miner[k])
	})
	g.Version = func(endpoint string) (string, error) {
		image, _ := mainnetService(t, doc, endpoints[endpoint])
		m := regexp.MustCompile(`\Aollama/ollama:([0-9]+\.[0-9]+\.[0-9]+)@sha256:[0-9a-f]{64}\z`).FindStringSubmatch(image)
		if m == nil {
			t.Fatalf("%s runs %q, not a pinned ollama image", endpoints[endpoint], image)
		}
		return "ollama-" + m[1], nil
	}
	return g
}

func TestMainnetComputeIsWhatTheKitLaunches(t *testing.T) {
	doc := mainnetCompose(t)
	_, miner := mainnetService(t, doc, "miner")
	// The compose answer: each engine runs the settings the miner is told, the same expression, so that an override
	// in the .env moves both.
	for _, c := range []struct{ service, slots, kv string }{{"ollama", WorkSlotsEnv, WorkKVCacheEnv}, {"ollama-cpu", JudgeSlotsEnv, JudgeKVCacheEnv}} {
		_, env := mainnetService(t, doc, c.service)
		if env["OLLAMA_NUM_PARALLEL"] == "" || env["OLLAMA_NUM_PARALLEL"] != miner[c.slots] {
			t.Errorf("%s runs OLLAMA_NUM_PARALLEL %q, the miner is told %s %q", c.service, env["OLLAMA_NUM_PARALLEL"], c.slots, miner[c.slots])
		}
		if env["OLLAMA_KV_CACHE_TYPE"] == "" || env["OLLAMA_KV_CACHE_TYPE"] != miner[c.kv] {
			t.Errorf("%s runs OLLAMA_KV_CACHE_TYPE %q, the miner is told %s %q", c.service, env["OLLAMA_KV_CACHE_TYPE"], c.kv, miner[c.kv])
		}
	}
	_, judgeEnv := mainnetService(t, doc, "ollama-cpu")
	_, workEnv := mainnetService(t, doc, "ollama")
	g := mainnetGate(t, doc, nil)
	kinds := map[modelregistrytypes.ModelKind]int{}
	ids := app.DecidedMainnetRecordIDs()
	if len(ids) != 7 {
		t.Fatalf("%d decided records", len(ids))
	}
	for _, id := range ids {
		kind, engines, compute, ok := app.DecidedMainnetCompute(id)
		if !ok {
			t.Fatalf("%s: listed and not found", id)
		}
		kinds[kind]++
		f := Fiche{Kind: kind, Engines: engines, Compute: compute}
		switch kind {
		case modelregistrytypes.ModelKind_MODEL_KIND_TEXT, modelregistrytypes.ModelKind_MODEL_KIND_JUDGE:
			role := RoleWork
			if kind == modelregistrytypes.ModelKind_MODEL_KIND_JUDGE {
				role = RoleJudge
			}
			// The gate answer, against the table's: the config_hash this machine sends is the record's digest.
			digest, differs, unknown := g.configuration(f, g.machine(role))
			if len(differs) > 0 || len(unknown) > 0 || digest == "" || digest != compute.Digest() {
				t.Errorf("%s (%s): the gate gives %q, %v, %v; the record's digest is %s", id, role, digest, differs, unknown, compute.Digest())
			}
			// The context is not compared by the gate: the kit imposes the record's on every inference (num_ctx,
			// serve_gate.go). The judge's engine is launched with the same, so a call without one runs it too.
			if role == RoleJudge && judgeEnv["OLLAMA_CONTEXT_LENGTH"] != itoa(compute.ContextTokens) {
				t.Errorf("%s: the judge engine runs a context of %s, the record %d", id, judgeEnv["OLLAMA_CONTEXT_LENGTH"], compute.ContextTokens)
			}
		case modelregistrytypes.ModelKind_MODEL_KIND_EMBEDDING:
			// No gate reads the embedder (the roles are work and judge): it runs on the work engine, whose settings
			// it must carry.
			if itoa(compute.ParallelSlots) != defaultOf(workEnv["OLLAMA_NUM_PARALLEL"]) || compute.KvCacheType != defaultOf(workEnv["OLLAMA_KV_CACHE_TYPE"]) {
				t.Errorf("%s: compute %+v, the work engine runs %q slots and a %q cache", id, compute, workEnv["OLLAMA_NUM_PARALLEL"], workEnv["OLLAMA_KV_CACHE_TYPE"])
			}
		default:
			t.Errorf("%s: kind %s", id, kind)
		}
	}
	if kinds[modelregistrytypes.ModelKind_MODEL_KIND_TEXT] != 5 || kinds[modelregistrytypes.ModelKind_MODEL_KIND_JUDGE] != 1 ||
		kinds[modelregistrytypes.ModelKind_MODEL_KIND_EMBEDDING] != 1 {
		t.Errorf("kinds %v", kinds)
	}
}

// The same gate refuses a machine launched otherwise: the check above is not one that passes whatever runs.
func TestMainnetComputeGateRefusesAnotherLaunch(t *testing.T) {
	doc := mainnetCompose(t)
	kind, engines, compute, ok := app.DecidedMainnetCompute("text-8gb")
	if !ok {
		t.Fatal("text-8gb has no decided record")
	}
	f := Fiche{Kind: kind, Engines: engines, Compute: compute}
	for name, o := range map[string]map[string]string{
		"two slots":  {WorkSlotsEnv: "2"},
		"a q8 cache": {WorkKVCacheEnv: "q8_0"},
	} {
		g := mainnetGate(t, doc, o)
		if digest, differs, _ := g.configuration(f, g.machine(RoleWork)); digest != "" || len(differs) == 0 {
			t.Errorf("%s: the gate gives %q, %v", name, digest, differs)
		}
	}
	g := mainnetGate(t, doc, nil)
	g.Version = func(string) (string, error) { return "ollama-0.34.5", nil }
	if digest, differs, _ := g.configuration(f, g.machine(RoleWork)); digest != "" || len(differs) == 0 {
		t.Errorf("another engine: the gate gives %q, %v", digest, differs)
	}
}

func itoa(n uint32) string { return strconv.FormatUint(uint64(n), 10) }
