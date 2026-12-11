package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// fitCatalogFile is a catalog file of test, for the bench option that reads one instead of the registry: made-up
// ids at the minimums of the hardware ladder, one per range. The chain prints a uint64 as a string, and the
// file may hold either.
const fitCatalogFile = `[
 {"id": "file/e4b-q4", "min_mem_mb": "6000"},
 {"id": "file/12b-q4", "min_mem_mb": 9200},
 {"id": "file/27b-q4", "min_mem_mb": "19500"}
]`

// The registry of these benches is a fake chain that answers the two reads of the registry with JSON in the
// shape `query modelregistry models --output json` prints: enums by name, a uint64 as a string of digits, a
// uint32 as a number.
type fitChain struct {
	t               *testing.T
	current, models string // JSON answers; "" fails the read
	params          string // the jobs parameters; "" fails the query
}

func (f *fitChain) Read(args ...string) (wire.Object, error) {
	var answer string
	switch strings.Join(args, " ") {
	case "query modelregistry current-models 0 --output json":
		answer = f.current
	case "query modelregistry models --output json":
		answer = f.models
	default:
		f.t.Fatalf("unexpected read %q", args)
	}
	if answer == "" {
		return nil, errors.New("node unreachable")
	}
	return wire.Parse([]byte(answer))
}

func (f *fitChain) Query(sub string, pos ...string) (wire.Object, error) {
	if sub != "params" || len(pos) != 0 {
		f.t.Fatalf("fit queried %q %q", sub, pos)
	}
	if f.params == "" {
		return nil, errors.New("node unreachable")
	}
	return wire.Parse([]byte(f.params))
}

func (f *fitChain) Tx(sub string, pos, flags []string) (string, error) {
	f.t.Fatalf("fit signed %q", sub)
	return "", nil
}

func (f *fitChain) Fate(string) (uint64, bool) { return 0, false }

type fitRecord = map[string]any

// fitText is a text model of the registry: active since height 10, ollama, one slot, a 4096 token context.
func fitText(id string, memMB uint64) fitRecord {
	return fitRecord{
		"id": id, "kind": "MODEL_KIND_TEXT", "min_mem_mb": fmt.Sprint(memMB), "activate_height": "10",
		"engines": []any{"ollama-0.34.4"},
		"compute": fitRecord{"engine": "ollama-0.34.4", "kv_cache_type": "f16", "parallel_slots": 1, "context_tokens": 4096},
	}
}

// fitWith returns a copy of r with one field set, or removed when v is nil.
func fitWith(r fitRecord, field string, v any) fitRecord {
	out := fitRecord{}
	for k, x := range r {
		out[k] = x
	}
	if v == nil {
		delete(out, field)
	} else {
		out[field] = v
	}
	return out
}

func fitCompute(r fitRecord, slots, context int) fitRecord {
	return fitWith(r, "compute", fitRecord{"engine": "ollama-0.34.4", "kv_cache_type": "f16", "parallel_slots": slots, "context_tokens": context})
}

// fitRegistry is a registry read at height 100.
func fitRegistry(t *testing.T, recs ...fitRecord) *fitChain {
	t.Helper()
	b, err := json.Marshal(fitRecord{"models": recs})
	if err != nil {
		t.Fatal(err)
	}
	return &fitChain{t: t, current: `{"height":"100"}`, models: string(b), params: `{"params":{"enforce_model_registry":false}}`}
}

// fitTextW is fitText with a weights artifact of the given size in bytes, so the model's budget is its own.
func fitTextW(id string, classMB, weightsBytes uint64) fitRecord {
	return fitWith(fitText(id, classMB), "artifacts", []any{fitRecord{
		"role": "ARTIFACT_ROLE_WEIGHTS", "path": id + ".gguf", "size_bytes": fmt.Sprint(weightsBytes),
		"sha256": strings.Repeat("ab", 32), "merkle_root": strings.Repeat("cd", 32),
	}})
}

// fitLadder is the registry of the benches: one text model per range, each declaring the card class of the genesis
// registry (8192, 12288, 24576, 32768 and 49152 MB; 16384 for the made-up 12B model at Q8) and carrying the size of
// its weights file; the budget of each (6977, 9000, 14173, 18172, 23639 and 30075 MB) is computed from them.
func fitLadder(t *testing.T) *fitChain {
	t.Helper()
	return fitRegistry(t, fitTextW("m-e4b-q4", 8192, 5302272352), fitTextW("m-12b-q4", 12288, 7381382240),
		fitTextW("m-12b-q8", 16384, 12700000000), fitTextW("m-27b-q4", 24576, 16810714400),
		fitTextW("m-27b-q6", 32768, 22430999840), fitTextW("m-27b-q8", 49152, 29047084320))
}

// fitRig is what `fit` reads the chain through in a bench, and what it asked for.
type fitRig struct {
	chain    *fitChain
	buildErr error  // the chain CLI cannot be started
	built    int    // how many times the chain was asked for
	node     string // the node of the last ask
}

func (r *fitRig) run(t *testing.T, env map[string]string, smi hw.Run, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	deps := fitDeps{run: smi, env: env, root: t.TempDir(), stdout: &out, stderr: &errb,
		chain: func(node string) (models.Chain, error) {
			r.built++
			r.node = node
			if r.buildErr != nil {
				return nil, r.buildErr
			}
			return r.chain, nil
		}}
	rc := fitMain(deps, args)
	return rc, out.String(), errb.String()
}

const fitUUID = "GPU-1f2e3d4c-5b6a-7980-a1b2-c3d4e5f60718"

// fakeSMI answers the queries of the hardware reading with one card of the given memory, in MB, the driver
// keeping nothing for itself: what is not in use is free.
func fakeSMI(total, used int) hw.Run { return fakeSMIFree(total, used, total-used) }

// fakeSMIFree is fakeSMI with the free memory the driver reports given apart from the rest; the driver
// does not say whether the card drives a display.
func fakeSMIFree(total, used, free int) hw.Run { return fakeSMIDisplay(total, used, free, "[N/A]") }

// fakeSMIDisplay is fakeSMIFree with what nvidia-smi answers for display_active ("Enabled", "Disabled").
func fakeSMIDisplay(total, used, free int, display string) hw.Run {
	return func(argv []string, _ time.Duration) (int, string, string, error) {
		fields := strings.Split(strings.TrimPrefix(argv[1], "--query-gpu="), ",")
		var row []string
		for _, f := range fields {
			switch f {
			case "uuid":
				row = append(row, fitUUID)
			case "memory.total":
				row = append(row, fmt.Sprint(total))
			case "memory.used":
				row = append(row, fmt.Sprint(used))
			case "memory.free":
				row = append(row, fmt.Sprint(free))
			case "name":
				row = append(row, "NVIDIA Fake Card")
			case "display_active":
				row = append(row, display)
			default:
				row = append(row, "[N/A]")
			}
		}
		return 0, strings.Join(row, ", ") + "\n", "", nil
	}
}

func fitRunVerb(t *testing.T, smi hw.Run, args ...string) (int, string, string) {
	t.Helper()
	return fitRunVerbEnv(t, map[string]string{}, smi, args...)
}

func fitRunVerbEnv(t *testing.T, env map[string]string, smi hw.Run, args ...string) (int, string, string) {
	t.Helper()
	return (&fitRig{chain: fitLadder(t)}).run(t, env, smi, args...)
}

type fitAnswer struct {
	Model        string `json:"model"`
	Operator     bool   `json:"operator"`
	Fits         bool   `json:"fits"`
	UsableMB     uint64 `json:"usable_mb"`
	SettingsFrom string `json:"settings_from"`
	Env          []string
}

func fitDecode(t *testing.T, out string) fitAnswer {
	t.Helper()
	var a fitAnswer
	if err := json.Unmarshal([]byte(out), &a); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	return a
}

// TestFitVerbOnEachRange is the bench of G128 and G131 through the verb the kit runs: on a card of each range
// the verb names the largest entry that fits, with the safe setting, and the 32 and 48 GB cards get the Q6
// and Q8 entries.
func TestFitVerbOnEachRange(t *testing.T) {
	for _, c := range []struct {
		name  string
		total int
		model string
	}{
		{"8 GB", 8188, "m-e4b-q4"}, {"12 GB", 12288, "m-12b-q4"}, {"16 GB", 16376, "m-12b-q8"},
		{"24 GB", 24564, "m-27b-q4"}, {"32 GB", 32607, "m-27b-q6"}, {"48 GB", 49140, "m-27b-q8"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rc, out, stderr := fitRunVerb(t, fakeSMI(c.total, 300), "--json")
			if rc != exitStopped {
				t.Fatalf("rc %d: %s", rc, stderr)
			}
			a := fitDecode(t, out)
			if a.Model != c.model || !a.Fits || a.Operator || len(a.Env) != 2 || a.Env[0] != "OLLAMA_NUM_PARALLEL=1" || a.Env[1] != "OLLAMA_CONTEXT_LENGTH=4096" {
				t.Fatalf("%+v", a)
			}
		})
	}
}

func TestFitVerbOtherUsesLowerThePick(t *testing.T) {
	rc, out, _ := fitRunVerb(t, fakeSMI(24564, 9000), "--json")
	// 15564 MB free, all usable: the 14173 MB entry fits and the 18172 MB one does not.
	if a := fitDecode(t, out); rc != exitStopped || a.Model != "m-12b-q8" || a.UsableMB != 24564-9000 {
		t.Fatalf("rc %d %+v", rc, a)
	}
	// The verb says what the other uses cost, so an operator whose own engine holds the card can tell.
	if _, _, stderr := fitRunVerb(t, fakeSMI(24564, 9000), "--json"); !strings.Contains(stderr, "stop it and run fit again") {
		t.Fatalf("no note on what is in use: %q", stderr)
	}
}

func TestFitVerbOperatorModel(t *testing.T) {
	rc, out, _ := fitRunVerb(t, fakeSMI(24564, 0), "--json", "--model", "m-e4b-q4")
	if a := fitDecode(t, out); rc != exitStopped || a.Model != "m-e4b-q4" || !a.Operator || !a.Fits {
		t.Fatalf("rc %d %+v", rc, a)
	}
	// A model the card cannot hold is still named, the verb fails and says by how much.
	rc, out, stderr := fitRunVerb(t, fakeSMI(24564, 0), "--json", "--model", "m-27b-q8")
	if a := fitDecode(t, out); rc != exitFailed || a.Fits || a.Model != "m-27b-q8" || !strings.Contains(stderr, "short by") {
		t.Fatalf("rc %d %+v %q", rc, a, stderr)
	}
	// It says what the model asks (its own budget, not a share of the card) and the card class it is declared for.
	if !strings.Contains(stderr, "it needs 30075 MB free, on a card of at least 48169 MB") || !strings.Contains(out, `"need_mb":30075`) {
		t.Fatalf("the need is not said: out %q err %q", out, stderr)
	}
	if rc, _, stderr := fitRunVerb(t, fakeSMI(24564, 0), "--model", "m-nothing"); rc != exitRefused || !strings.Contains(stderr, "not in the registry") {
		t.Fatalf("unknown model: rc %d %q", rc, stderr)
	}
}

func TestFitVerbRefusesWhatItCannotDecide(t *testing.T) {
	// The free memory cannot be read: a card is not read as one with nothing in use.
	noFree := func(argv []string, d time.Duration) (int, string, string, error) {
		if strings.Contains(argv[1], "memory.free") && !strings.Contains(argv[1], "memory.total") {
			return 2, "", "driver refused", nil
		}
		return fakeSMI(24564, 0)(argv, d)
	}
	if rc, out, stderr := fitRunVerb(t, noFree); rc != exitUnproven || out != "" || !strings.Contains(stderr, "free memory") {
		t.Fatalf("free memory unread: rc %d out %q err %q", rc, out, stderr)
	}
	// A card too small for the smallest model: a verdict, not an unknown.
	if rc, out, stderr := fitRunVerb(t, fakeSMI(2000, 0)); rc != exitFailed || out != "" || !strings.Contains(stderr, "no registered model fits") {
		t.Fatalf("small card: rc %d out %q err %q", rc, out, stderr)
	}
	// A file the operator asked for and the verb cannot read whole is refused, and reads no registry.
	bad := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(bad, []byte(`[{"id":"a","min_mem_mb":"-3"}]`), 0o600)
	rig := &fitRig{chain: fitLadder(t)}
	if rc, _, stderr := rig.run(t, map[string]string{}, fakeSMI(24564, 0), "--catalog", bad); rc != exitRefused || rig.built != 0 {
		t.Fatalf("bad catalog: rc %d %q, chain asked %d times", rc, stderr, rig.built)
	}
	if rc, _, _ := rig.run(t, map[string]string{}, fakeSMI(24564, 0), "--catalog", filepath.Join(t.TempDir(), "missing.json")); rc != exitRefused {
		t.Fatalf("missing catalog: rc %d", rc)
	}
	if rc, _, _ := rig.run(t, map[string]string{}, fakeSMI(24564, 0), "--extra"); rc != exitRefused {
		t.Fatalf("unknown flag: rc %d", rc)
	}
}

// TestFitReadsNoNetworkDeclaration: `fit` runs before the miner is set up (it is how the model of the
// settings gets chosen), so a settings file that names a network whose declaration is not complete yet does
// not stop it, while a verb that signs for the chain is still refused.
func TestFitReadsNoNetworkDeclaration(t *testing.T) {
	pointVerbsAt(t, "chain_id=\n")
	if err := applyNetwork("keys"); err == nil {
		t.Fatal("control: keys accepted an undeclared network")
	}
	if err := applyNetwork("fit"); err != nil {
		t.Fatalf("fit read the undeclared network: %v", err)
	}
}

// TestFitOnAMachineWithoutACard: no nvidia-smi, or the installer told there is none, is a verdict, the one the
// probe gives (a machine without a card is not a GPU miner); a toolkit that cannot hand the cards over is not.
func TestFitOnAMachineWithoutACard(t *testing.T) {
	noDriver := func([]string, time.Duration) (int, string, string, error) { return 0, "", "", os.ErrNotExist }
	rc, out, stderr := fitRunVerb(t, noDriver)
	if rc != exitFailed || out != "" || !strings.Contains(stderr, "no NVIDIA card") {
		t.Fatalf("no driver: rc %d out %q err %q", rc, out, stderr)
	}
	rc, out, stderr = fitRunVerbEnv(t, map[string]string{"DENDRA_HW_CARDS": "none"}, fakeSMI(24564, 0))
	if rc != exitFailed || out != "" || !strings.Contains(stderr, "no NVIDIA card") {
		t.Fatalf("told none: rc %d out %q err %q", rc, out, stderr)
	}
	rc, out, stderr = fitRunVerbEnv(t, map[string]string{"DENDRA_HW_CARDS": "no_toolkit"}, fakeSMI(24564, 0))
	if rc != exitUnproven || out != "" || !strings.Contains(stderr, "no_toolkit") {
		t.Fatalf("no toolkit: rc %d out %q err %q", rc, out, stderr)
	}
}

// TestFitOnARunningMiner: a 24 GB card whose own engine holds the tier-5 model reads 20500 MB in use. The
// verb does not say that nothing fits (a verdict on the card, exit 1); it says what is in the way and asks to
// stop the engine, exit 3. The same holds for an operator's model that fits the empty card.
func TestFitOnARunningMiner(t *testing.T) {
	rc, out, stderr := fitRunVerb(t, fakeSMI(24564, 20500), "--json")
	if rc != exitUnproven || out != "" || !strings.Contains(stderr, "stop the miner and its engine") || !strings.Contains(stderr, "m-27b-q4") {
		t.Fatalf("rc %d out %q err %q", rc, out, stderr)
	}
	rc, out, stderr = fitRunVerb(t, fakeSMI(24564, 20500), "--json", "--model", "m-12b-q4")
	if rc != exitUnproven || !strings.Contains(stderr, "stop the miner and its engine") {
		t.Fatalf("operator model: rc %d err %q", rc, stderr)
	}
	// The operator's model is a choice made (fit_cli.go::fitMain prints it), then left undecided: the document
	// names that model and says it does not fit now.
	var doc struct {
		Model    string `json:"model"`
		Operator bool   `json:"operator"`
		Fits     bool   `json:"fits"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Model != "m-12b-q4" || !doc.Operator || doc.Fits {
		t.Fatalf("operator model: out %q (%v)", out, err)
	}
	// A card too small for every model, in use or not, stays a verdict.
	if rc, _, _ := fitRunVerb(t, fakeSMI(2000, 1500)); rc != exitFailed {
		t.Fatalf("small card in use: rc %d", rc)
	}
}

// TestFitOnTheRealCardOfTheReview is the same card as fit_test.go::TestRealCardOfTheReview through the verb:
// 1133 MB in use, 260 kept by the driver, 6759 free.
func TestFitOnTheRealCardOfTheReview(t *testing.T) {
	rc, out, stderr := fitRunVerb(t, fakeSMIFree(8151, 1133, 6759), "--json")
	if rc != exitUnproven || out != "" || !strings.Contains(stderr, "m-e4b-q4 would fit") {
		t.Fatalf("rc %d out %q err %q", rc, out, stderr)
	}
	rc, out, _ = fitRunVerb(t, fakeSMIFree(8151, 0, 7891), "--json")
	if a := fitDecode(t, out); rc != exitStopped || a.Model != "m-e4b-q4" || a.UsableMB != 7891 {
		t.Fatalf("rc %d %+v", rc, a)
	}
}

// TestFitOnACardThatDrivesADisplay is the owner's decision R227: the headroom stays, and an 8 GB card that
// also drives the screen serves no model. The verb says so as a verdict the operator can read, never as a
// memory error later. The card is the one of the review, the display on it as nvidia-smi reports it.
func TestFitOnACardThatDrivesADisplay(t *testing.T) {
	const display = "drives a display"
	const move = "connect the display to another card or to the processor's graphics"
	rc, out, stderr := fitRunVerb(t, fakeSMIDisplay(8151, 1133, 6759, "Enabled"), "--json")
	if rc != exitFailed || out != "" || !strings.Contains(stderr, display) || !strings.Contains(stderr, move) ||
		!strings.Contains(stderr, "m-e4b-q4") || !strings.Contains(stderr, "6759 MB") || !strings.Contains(stderr, "6977 MB") {
		t.Fatalf("display on: rc %d out %q err %q", rc, out, stderr)
	}
	// The operator's model on the same card: the same verdict.
	rc, _, stderr = fitRunVerb(t, fakeSMIDisplay(8151, 1133, 6759, "Enabled"), "--model", "m-e4b-q4")
	if rc != exitFailed || !strings.Contains(stderr, display) || !strings.Contains(stderr, move) {
		t.Fatalf("operator model, display on: rc %d err %q", rc, stderr)
	}
	// No display on the card: what holds the memory is something else, the miner's engine maybe; not decided.
	rc, _, stderr = fitRunVerb(t, fakeSMIDisplay(8151, 1133, 6759, "Disabled"))
	if rc != exitUnproven || strings.Contains(stderr, display) || !strings.Contains(stderr, "stop the miner and its engine") {
		t.Fatalf("display off: rc %d err %q", rc, stderr)
	}
	// The driver does not say: not decided, and the operator is told both causes (rule of zero: unknown is
	// not "no display").
	rc, _, stderr = fitRunVerb(t, fakeSMIFree(8151, 1133, 6759))
	if rc != exitUnproven || !strings.Contains(stderr, "if the card drives a display, "+move) ||
		!strings.Contains(stderr, "stop the miner and its engine") {
		t.Fatalf("display unknown: rc %d err %q", rc, stderr)
	}
	// A larger card that drives a display still serves; when the display's use costs it a model, the note
	// says so. 17000 MB free is under the 18172 MB the 24 GB entry asks and over the 14173 MB of the 16 GB one;
	// empty, the 24 GB one.
	rc, out, stderr = fitRunVerb(t, fakeSMIDisplay(24564, 7564, 17000, "Enabled"), "--json")
	if a := fitDecode(t, out); rc != exitStopped || a.Model != "m-12b-q8" ||
		!strings.Contains(stderr, "[i]") || !strings.Contains(stderr, display) || !strings.Contains(stderr, "m-27b-q4") {
		t.Fatalf("display costs a model: rc %d %+v err %q", rc, a, stderr)
	}
	// A display that costs nothing is not mentioned.
	rc, out, stderr = fitRunVerb(t, fakeSMIDisplay(24564, 500, 24064, "Enabled"), "--json")
	if a := fitDecode(t, out); rc != exitStopped || a.Model != "m-27b-q4" || stderr != "" {
		t.Fatalf("display costs nothing: rc %d %+v err %q", rc, a, stderr)
	}
}

// TestFitVerbSettingsComeFromTheRegistry: the context and the parallelism `fit` announces are the compute
// configuration of the model it picks, so two models that pin another context
// give another answer on two cards, and the verb says where the settings come from.
func TestFitVerbSettingsComeFromTheRegistry(t *testing.T) {
	chain := fitRegistry(t, fitCompute(fitText("small", 6000), 1, 2048), fitCompute(fitText("large", 9200), 2, 8192))
	rig := &fitRig{chain: chain}
	for _, c := range []struct {
		total int
		model string
		env   []string
	}{
		{8188, "small", []string{"OLLAMA_NUM_PARALLEL=1", "OLLAMA_CONTEXT_LENGTH=2048"}},
		{12288, "large", []string{"OLLAMA_NUM_PARALLEL=2", "OLLAMA_CONTEXT_LENGTH=8192"}},
	} {
		rc, out, stderr := rig.run(t, map[string]string{}, fakeSMI(c.total, 300), "--json")
		a := fitDecode(t, out)
		if rc != exitStopped || a.Model != c.model || a.SettingsFrom != "registry" || strings.Join(a.Env, " ") != strings.Join(c.env, " ") || stderr != "" {
			t.Fatalf("%d MB: rc %d %+v err %q", c.total, rc, a, stderr)
		}
	}
	// The operator's model on the large card: its own settings.
	rc, out, _ := rig.run(t, map[string]string{}, fakeSMI(12288, 300), "--json", "--model", "small")
	if a := fitDecode(t, out); rc != exitStopped || a.Model != "small" || !a.Operator || a.Env[1] != "OLLAMA_CONTEXT_LENGTH=2048" {
		t.Fatalf("operator: rc %d %+v", rc, a)
	}
	// The text form names the settings and their source.
	rc, out, _ = rig.run(t, map[string]string{}, fakeSMI(12288, 300))
	if rc != exitStopped || !strings.Contains(out, "setting OLLAMA_CONTEXT_LENGTH=8192") || !strings.Contains(out, "settings from: registry") {
		t.Fatalf("text: rc %d %q", rc, out)
	}
}

// TestFitVerbRecordWithNoComputeFallsBackAndSaysSo: a record that pins no compute configuration starts from the
// kit's safe fallback, and the verb says the kit will not serve it until the record carries one.
func TestFitVerbRecordWithNoComputeFallsBackAndSaysSo(t *testing.T) {
	rig := &fitRig{chain: fitRegistry(t, fitWith(fitText("old", 6000), "compute", nil))}
	rc, out, stderr := rig.run(t, map[string]string{}, fakeSMI(24564, 0), "--json")
	a := fitDecode(t, out)
	if rc != exitStopped || a.Model != "old" || a.SettingsFrom != "fallback" || strings.Join(a.Env, " ") != "OLLAMA_NUM_PARALLEL=1 OLLAMA_CONTEXT_LENGTH=4096" {
		t.Fatalf("rc %d %+v", rc, a)
	}
	if !strings.Contains(stderr, "no compute configuration") || !strings.Contains(stderr, "will not serve it") {
		t.Fatalf("the fallback is not said: %q", stderr)
	}
}

// TestFitVerbRecordWithNoComputeFollowsTheServeGate: while the chain enforces its registry, or when the parameter
// cannot be read, a record with no compute configuration is left out and named (the kit would not serve it), and
// the pick is made among the others; with no other, nothing is decided (exit 3).
func TestFitVerbRecordWithNoComputeFollowsTheServeGate(t *testing.T) {
	old := fitWith(fitText("old", 30000), "compute", nil)
	for name, params := range map[string]string{"enforced": `{"params":{"enforce_model_registry":true}}`, "unread": ""} {
		rig := &fitRig{chain: fitRegistry(t, fitText("ok", 6000), old)}
		rig.chain.params = params
		rc, out, stderr := rig.run(t, map[string]string{}, fakeSMI(49140, 0), "--json")
		if a := fitDecode(t, out); rc != exitStopped || a.Model != "ok" || a.SettingsFrom != "registry" ||
			!strings.Contains(stderr, "[i] registry model old is left out of the choice") || !strings.Contains(stderr, "no compute configuration") {
			t.Fatalf("%s: rc %d out %q err %q", name, rc, out, stderr)
		}
		alone := &fitRig{chain: fitRegistry(t, old)}
		alone.chain.params = params
		if rc, out, stderr := alone.run(t, map[string]string{}, fakeSMI(49140, 0), "--json"); rc != exitUnproven || out != "" || !strings.Contains(stderr, "old") {
			t.Fatalf("%s alone: rc %d out %q err %q", name, rc, out, stderr)
		}
	}
}

// TestFitVerbRegistryThatCannotBeReadDecidesNothing: a registry the verb cannot read is "not decided", with
// the reason and what to do, never a choice among nothing, and no choice at all: not by default, not for the
// operator's model. The chain CLI that cannot even be started is the same.
func TestFitVerbRegistryThatCannotBeReadDecidesNothing(t *testing.T) {
	for name, spoil := range map[string]func(*fitRig){
		"models unread":         func(r *fitRig) { r.chain.models = "" },
		"current models unread": func(r *fitRig) { r.chain.current = "" },
		"records not a list":    func(r *fitRig) { r.chain.models = `{"models":"x"}` },
		"chain CLI not found":   func(r *fitRig) { r.buildErr = errors.New("dendrad: not found") },
	} {
		for _, args := range [][]string{{"--json"}, {"--json", "--model", "m-e4b-q4"}} {
			rig := &fitRig{chain: fitLadder(t)}
			spoil(rig)
			rc, out, stderr := rig.run(t, map[string]string{}, fakeSMI(24564, 0), args...)
			if rc != exitUnproven || out != "" || !strings.Contains(stderr, "registry") || !strings.Contains(stderr, "nothing is chosen") {
				t.Fatalf("%s %v: rc %d out %q err %q", name, args, rc, out, stderr)
			}
		}
	}
}

// TestFitVerbRegistryWithNoCandidateIsNotAVerdictOnTheCard: a registry that reads and lists no text model the
// kit can pick (a judge, an embedder, a revoked model, a model with no figure) is "not decided", never "no model
// fits this machine"; every record left out is listed with its reason.
func TestFitVerbRegistryWithNoCandidateIsNotAVerdictOnTheCard(t *testing.T) {
	rig := &fitRig{chain: fitRegistry(t,
		fitWith(fitText("judge-1", 9000), "kind", "MODEL_KIND_JUDGE"),
		fitWith(fitText("old", 6000), "revoked_height", "5"),
		fitWith(fitText("nofigure", 6000), "min_mem_mb", nil))}
	rc, out, stderr := rig.run(t, map[string]string{}, fakeSMI(49140, 0), "--json")
	if rc != exitUnproven || out != "" || strings.Contains(stderr, "no registered model fits") {
		t.Fatalf("rc %d out %q err %q", rc, out, stderr)
	}
	for _, want := range []string{"judge-1", "not a text model", "old", "revoked at height 5", "nofigure", "min_mem_mb", "no verdict on the card"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("%q is not said: %q", want, stderr)
		}
	}
}

// TestFitVerbTellsOfARecordItCannotUseOnly: a record that should be a candidate and is not usable is named, with
// the reason, once the choice is made among the others; the ordinary exclusions (judge, embedder, revoked) are
// not noise.
func TestFitVerbTellsOfARecordItCannotUseOnly(t *testing.T) {
	rig := &fitRig{chain: fitRegistry(t, fitText("ok", 6000),
		fitWith(fitText("nofigure", 30000), "min_mem_mb", nil),
		fitWith(fitText("judge-1", 9000), "kind", "MODEL_KIND_JUDGE"),
		fitWith(fitText("emb", 500), "kind", "MODEL_KIND_EMBEDDING"),
		fitWith(fitText("old", 9000), "revoked_height", "5"))}
	rc, out, stderr := rig.run(t, map[string]string{}, fakeSMI(49140, 0), "--json")
	if a := fitDecode(t, out); rc != exitStopped || a.Model != "ok" {
		t.Fatalf("rc %d out %q err %q", rc, out, stderr)
	}
	if !strings.Contains(stderr, "[i] registry model nofigure is left out of the choice") || !strings.Contains(stderr, "min_mem_mb") {
		t.Fatalf("the record with no figure is not named: %q", stderr)
	}
	for _, quiet := range []string{"judge-1", "emb", "old"} {
		if strings.Contains(stderr, quiet) {
			t.Fatalf("%s is the ordinary case and is not reported: %q", quiet, stderr)
		}
	}
}

// TestFitVerbReadsTheRegistryFromTheNodeItIsGiven: --node wins over DENDRA_NODE, which wins over the chain CLI's
// own; the registry is not read before the cards, so a machine without a card gets its verdict without a node.
func TestFitVerbReadsTheRegistryFromTheNodeItIsGiven(t *testing.T) {
	for _, c := range []struct {
		env  map[string]string
		args []string
		node string
	}{
		{map[string]string{}, nil, ""},
		{map[string]string{"DENDRA_NODE": "tcp://env:26657"}, nil, "tcp://env:26657"},
		{map[string]string{"DENDRA_NODE": "tcp://env:26657"}, []string{"--node", "tcp://flag:26657"}, "tcp://flag:26657"},
	} {
		rig := &fitRig{chain: fitLadder(t)}
		if rc, _, stderr := rig.run(t, c.env, fakeSMI(24564, 0), c.args...); rc != exitStopped || rig.node != c.node || rig.built != 1 {
			t.Fatalf("%v %v: rc %d node %q built %d err %q", c.env, c.args, rc, rig.node, rig.built, stderr)
		}
	}
	rig := &fitRig{chain: fitLadder(t)}
	noDriver := func([]string, time.Duration) (int, string, string, error) { return 0, "", "", os.ErrNotExist }
	if rc, _, _ := rig.run(t, map[string]string{}, noDriver); rc != exitFailed || rig.built != 0 {
		t.Fatalf("no card: rc %d, the chain was asked for %d times", rc, rig.built)
	}
}

// TestFitVerbCatalogFileIsABenchOption: --catalog <file> still reads a table of {id, min_mem_mb} and never the
// registry; it pins no settings, so the pick starts from the safe fallback, and it does not go with --node.
func TestFitVerbCatalogFileIsABenchOption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog.json")
	if err := os.WriteFile(path, []byte(fitCatalogFile), 0o600); err != nil {
		t.Fatal(err)
	}
	rig := &fitRig{chain: fitLadder(t)}
	rc, out, stderr := rig.run(t, map[string]string{}, fakeSMI(24564, 0), "--catalog", path, "--json")
	a := fitDecode(t, out)
	if rc != exitStopped || a.Model != "file/27b-q4" || a.SettingsFrom != "fallback" || rig.built != 0 || stderr != "" {
		t.Fatalf("rc %d %+v chain asked %d times, err %q", rc, a, rig.built, stderr)
	}
	if rc, _, stderr := rig.run(t, map[string]string{}, fakeSMI(24564, 0), "--catalog", path, "--node", "tcp://x:1"); rc != exitRefused || !strings.Contains(stderr, "--node") {
		t.Fatalf("--catalog with --node: rc %d %q", rc, stderr)
	}
}
