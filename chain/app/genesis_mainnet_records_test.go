package app

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	"gopkg.in/yaml.v3"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// kitComposeDoc is the parsed compose file of the mainnet kit, anchors resolved.
func kitComposeDoc(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(kitComposePath(t))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// composeDefault is the default of a "${VAR:-default}" value of the compose file, or the value itself.
func composeDefault(t *testing.T, v any) string {
	t.Helper()
	s, ok := v.(string)
	if !ok {
		t.Fatalf("%v is not a text", v)
	}
	if m := regexp.MustCompile(`\A\$\{[A-Z_]+:-([^}]*)\}\z`).FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return s
}

func composeEnv(t *testing.T, doc map[string]any, service string) map[string]any {
	t.Helper()
	services, _ := doc["services"].(map[string]any)
	svc, _ := services[service].(map[string]any)
	env, ok := svc["environment"].(map[string]any)
	if !ok {
		t.Fatalf("the service %s has no environment written as a map", service)
	}
	return env
}

func TestMainnetEngineIsTheKitImage(t *testing.T) {
	doc := kitComposeDoc(t)
	services, _ := doc["services"].(map[string]any)
	n := 0
	for name, s := range services {
		svc, _ := s.(map[string]any)
		img, _ := svc["image"].(string)
		if !strings.HasPrefix(img, "ollama/") {
			continue
		}
		n++
		m := regexp.MustCompile(`\Aollama/ollama:([0-9]+\.[0-9]+\.[0-9]+)@sha256:[0-9a-f]{64}\z`).FindStringSubmatch(img)
		if m == nil || "ollama-"+m[1] != mainnetEngine {
			t.Errorf("%s runs %s, the genesis records name %s", name, img, mainnetEngine)
		}
	}
	if n < 2 {
		t.Fatalf("%d engine services in the compose file", n)
	}
}

func TestDecidedRecordsComputeIsTheKits(t *testing.T) {
	doc := kitComposeDoc(t)
	work, judge := composeEnv(t, doc, "ollama"), composeEnv(t, doc, "ollama-cpu")
	for _, c := range []struct {
		what    string
		env     map[string]any
		compute modelregistrytypes.ComputeConfig
	}{{"work", work, workCompute}, {"embedder", work, embedCompute}, {"judge", judge, judgeCompute}} {
		if got := composeDefault(t, c.env["OLLAMA_NUM_PARALLEL"]); got != strconv.Itoa(int(c.compute.ParallelSlots)) {
			t.Errorf("%s: the kit runs %s slots, the record %d", c.what, got, c.compute.ParallelSlots)
		}
		if got := composeDefault(t, c.env["OLLAMA_KV_CACHE_TYPE"]); got != c.compute.KvCacheType {
			t.Errorf("%s: the kit runs a %s cache, the record %s", c.what, got, c.compute.KvCacheType)
		}
		if c.compute.Engine != mainnetEngine || c.compute.Speculative {
			t.Errorf("%s: compute %+v", c.what, c.compute)
		}
	}
	if got := composeDefault(t, judge["OLLAMA_CONTEXT_LENGTH"]); got != strconv.Itoa(int(judgeCompute.ContextTokens)) {
		t.Errorf("judge: the kit's context is %s, the record's %d", got, judgeCompute.ContextTokens)
	}
	raw, err := os.ReadFile(filepath.Join("..", "cmd", "dendra-miner", "internal", "fit", "fit.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^const ContextTokens = ([0-9]+)$`).FindAllSubmatch(raw, -1)
	if len(m) != 1 || string(m[0][1]) != strconv.Itoa(int(workCompute.ContextTokens)) {
		t.Errorf("fit.go: %q, the work records' context %d", m, workCompute.ContextTokens)
	}
}

func TestDecidedRecordsAreOnePerPin(t *testing.T) {
	pins, err := mainnetWeightsPins()
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != len(decidedModelRecords) {
		t.Fatalf("%d pins, %d records", len(pins), len(decidedModelRecords))
	}
	for id := range pins {
		if _, ok := decidedModelRecords[id]; !ok {
			t.Errorf("%s: pinned, no record", id)
		}
	}
}

// genesisMeasures is a measure of every pin, with fabricated sizes and roots.
func genesisMeasures(t *testing.T, pins map[string]decidedWeights) []WeightsMeasure {
	t.Helper()
	var out []WeightsMeasure
	for i, id := range weightsPinIDs(pins) {
		out = append(out, WeightsMeasure{ID: id, Sha256: pins[id].Sha256, SizeBytes: strconv.Itoa(1000 + i),
			MerkleRoot: strings.Repeat(strconv.Itoa(i%10), 64)})
	}
	return out
}

func TestMainnetGenesisModelsWritesEveryRecord(t *testing.T) {
	pins, err := mainnetWeightsPins()
	if err != nil {
		t.Fatal(err)
	}
	ms := genesisMeasures(t, pins)
	got, err := MainnetGenesisModels(ms)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(pins) {
		t.Fatalf("%d records", len(got))
	}
	kinds := map[modelregistrytypes.ModelKind]int{}
	for i, m := range got {
		pin, rec, meas := pins[m.Id], decidedModelRecords[m.Id], ms[i]
		a := m.Artifacts
		if m.Id != meas.ID || len(a) != 1 || a[0].Sha256 != pin.Sha256 || strconv.FormatUint(a[0].SizeBytes, 10) != meas.SizeBytes ||
			a[0].MerkleRoot != meas.MerkleRoot || a[0].Format != "gguf" || a[0].Role != modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS {
			t.Errorf("%s: artifact %+v, measure %+v", m.Id, a, meas)
			continue
		}
		if m.ActivateHeight != 1 || m.RegisteredHeight != 1 || m.SunsetHeight != 0 || m.RevokedHeight != 0 || m.Replaces != "" ||
			m.BaseModelId != "" || len(m.Engines) != 1 || m.Engines[0] != mainnetEngine || m.Compute != rec.Compute ||
			m.Kind != rec.Kind || m.ParamCount != rec.ParamCount || m.License != rec.License {
			t.Errorf("%s: record %+v", m.Id, m)
		}
		kinds[m.Kind]++
		if p, work := decidedModelPrices[m.Id]; work {
			if a[0].Path != pin.Path || a[0].HfRepo != pin.HfRepo || a[0].HfRevision != pin.HfRevision || m.MinMemMb != p.ClassMemMb ||
				m.MinJobFeeUdndr != p.MinJobFeeUdndr || m.PriceOutPerMtokUdndr != p.PriceOutPerMtokUdndr || m.PriceInPerMtokUdndr != p.PriceInPerMtokUdndr {
				t.Errorf("%s: work record %+v", m.Id, m)
			}
		} else if a[0].Path != "sha256-"+pin.Sha256 || a[0].HfRepo != rec.SourceRepo || a[0].HfRevision != rec.SourceRevision ||
			m.MinMemMb != rec.MinMemMb || m.MinJobFeeUdndr != 0 || m.PriceOutPerMtokUdndr != 0 || m.PriceInPerMtokUdndr != 0 {
			t.Errorf("%s: service record %+v", m.Id, m)
		}
	}
	if kinds[modelregistrytypes.ModelKind_MODEL_KIND_TEXT] != 5 || kinds[modelregistrytypes.ModelKind_MODEL_KIND_JUDGE] != 1 ||
		kinds[modelregistrytypes.ModelKind_MODEL_KIND_EMBEDDING] != 1 {
		t.Errorf("kinds %v", kinds)
	}
	if got[len(got)-1].Id == "" || got[0].Id > got[1].Id {
		t.Errorf("not in byte order: %s, %s", got[0].Id, got[1].Id)
	}
	if m := got[indexOfModel(got, "qwen3:30b-a3b-instruct-2507-q4_K_M")]; m.MinMemMb != judgeCPUFloorMb {
		t.Errorf("judge asks %d", m.MinMemMb)
	}
	if err := (modelregistrytypes.GenesisState{Params: modelregistrytypes.DefaultParams(), Models: got}).Validate(); err != nil {
		t.Fatalf("the module's genesis refuses the records: %v", err)
	}
}

func indexOfModel(ms []modelregistrytypes.Model, id string) int {
	for i, m := range ms {
		if m.Id == id {
			return i
		}
	}
	return -1
}

func TestMainnetGenesisModelsRefusals(t *testing.T) {
	pins, err := mainnetWeightsPins()
	if err != nil {
		t.Fatal(err)
	}
	clone := func() map[string]decidedModelRecord {
		r := map[string]decidedModelRecord{}
		for k, v := range decidedModelRecords {
			r[k] = v
		}
		return r
	}
	ms := genesisMeasures(t, pins)
	judge, embed := "qwen3:30b-a3b-instruct-2507-q4_K_M", "nomic-embed-text"
	cases := []struct {
		name    string
		records func() map[string]decidedModelRecord
		ms      func() []WeightsMeasure
		want    string
	}{
		{"a pinned id not measured", clone, func() []WeightsMeasure { return ms[1:] }, "is pinned and not measured"},
		{"no measure at all", clone, func() []WeightsMeasure { return nil }, "is pinned and not measured"},
		{"a measure of an id not pinned", clone, func() []WeightsMeasure {
			x := append([]WeightsMeasure{}, ms...)
			return append(x, WeightsMeasure{ID: "text-9gb", Sha256: ms[0].Sha256, SizeBytes: "1", MerkleRoot: ms[0].MerkleRoot})
		}, `"text-9gb" is not a decided model id`},
		{"a measure with another sha256", clone, func() []WeightsMeasure {
			x := append([]WeightsMeasure{}, ms...)
			x[2].Sha256 = strings.Repeat("0", 64)
			return x
		}, "is not the pinned"},
		{"an id measured twice", clone, func() []WeightsMeasure { return append(append([]WeightsMeasure{}, ms...), ms[0]) }, "is measured twice"},
		{"a pinned id without a record", func() map[string]decidedModelRecord { r := clone(); delete(r, embed); return r }, nil, "has no decided record"},
		{"a record without a pin", func() map[string]decidedModelRecord {
			r := clone()
			r["text-9gb"] = r["text-8gb"]
			return r
		}, nil, "has a decided record and no weights pin"},
		{"a service id recorded as text", func() map[string]decidedModelRecord {
			r := clone()
			x := r[judge]
			x.Kind = modelregistrytypes.ModelKind_MODEL_KIND_TEXT
			r[judge] = x
			return r
		}, nil, "in decidedModelPrices: false"},
		{"a work id recorded as a judge", func() map[string]decidedModelRecord {
			r := clone()
			x := r["text-8gb"]
			x.Kind = modelregistrytypes.ModelKind_MODEL_KIND_JUDGE
			r["text-8gb"] = x
			return r
		}, nil, "in decidedModelPrices: true"},
		{"a work record with its own memory", func() map[string]decidedModelRecord {
			r := clone()
			x := r["text-8gb"]
			x.MinMemMb = 1
			r["text-8gb"] = x
			return r
		}, nil, "takes its memory from its class"},
		{"a service record without a source repository", func() map[string]decidedModelRecord {
			r := clone()
			x := r[embed]
			x.SourceRepo = ""
			r[embed] = x
			return r
		}, nil, "a service model has a registry blob and a source repository"},
		{"a record the module refuses", func() map[string]decidedModelRecord {
			r := clone()
			x := r["text-24gb"]
			x.ParamCount = 0
			r["text-24gb"] = x
			return r
		}, nil, "param_count must be > 0"},
		{"a judge above the floor", func() map[string]decidedModelRecord {
			r := clone()
			x := r[judge]
			x.MinMemMb = judgeCPUFloorMb + 1
			r[judge] = x
			return r
		}, nil, "judge"},
	}
	for _, c := range cases {
		m := ms
		if c.ms != nil {
			m = c.ms()
		}
		got, err := genesisModels(pins, c.records(), decidedModelPrices, m)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %d records, %v; want %q", c.name, len(got), err, c.want)
		}
	}
}

// The JSON written is what the module genesis reads back: the same records, a genesis the module accepts.
func TestMainnetGenesisModelsJSONReadsBack(t *testing.T) {
	pins, err := mainnetWeightsPins()
	if err != nil {
		t.Fatal(err)
	}
	ms := genesisMeasures(t, pins)
	data, n, err := MainnetGenesisModelsJSON(ms)
	if err != nil || n != len(pins) {
		t.Fatalf("%d records, %v", n, err)
	}
	want, _ := MainnetGenesisModels(ms)
	var gs modelregistrytypes.GenesisState
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	if err := cdc.UnmarshalJSON(append(append([]byte(`{"models":`), data...), '}'), &gs); err != nil {
		t.Fatal(err)
	}
	if len(gs.Models) != len(want) {
		t.Fatalf("%d records read back", len(gs.Models))
	}
	for i := range want {
		a, _ := cdc.MarshalJSON(&gs.Models[i])
		b, _ := cdc.MarshalJSON(&want[i])
		if !bytes.Equal(a, b) || gs.Models[i].Artifacts[0].MerkleRoot != want[i].Artifacts[0].MerkleRoot {
			t.Errorf("%s: read back %+v", want[i].Id, gs.Models[i])
		}
	}
	gs.Params = modelregistrytypes.DefaultParams()
	if err := gs.Validate(); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("[\n{")) || !bytes.HasSuffix(data, []byte("}\n]\n")) || bytes.Count(data, []byte("\n")) != n+2 {
		t.Errorf("not one record per line: %q", data[:40])
	}
}

func writeGenesisMeasuresFile(t *testing.T, path string, skip string) {
	t.Helper()
	pins, err := mainnetWeightsPins()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range genesisMeasures(t, pins) {
		if m.ID == skip {
			continue
		}
		if err := AppendMainnetWeightsMeasure(path, m); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWriteMainnetGenesisModels(t *testing.T) {
	dir := t.TempDir()
	meas, out := filepath.Join(dir, "m.jsonl"), filepath.Join(dir, "models.json")
	writeGenesisMeasuresFile(t, meas, "")
	data, n, err := WriteMainnetGenesisModels(meas, out)
	if err != nil || n != 7 {
		t.Fatalf("%d, %v", n, err)
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("written %d bytes, %v", len(got), err)
	}
	if st, _ := os.Stat(out); st.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", st.Mode())
	}
	if _, _, err := WriteMainnetGenesisModels(meas, out); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("over an output: %v", err)
	}
	if again, _ := os.ReadFile(out); !bytes.Equal(again, data) {
		t.Error("the output changed")
	}
}

func TestWriteMainnetGenesisModelsMakesTheModeOfAnUmask(t *testing.T) {
	dir := t.TempDir()
	meas, out := filepath.Join(dir, "m.jsonl"), filepath.Join(dir, "models.json")
	writeGenesisMeasuresFile(t, meas, "")
	old := syscallUmask(0o077)
	defer syscallUmask(old)
	if _, _, err := WriteMainnetGenesisModels(meas, out); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(out); st.Mode().Perm() != 0o644 {
		t.Errorf("mode %v under umask 077", st.Mode())
	}
}

func TestWriteMainnetGenesisModelsRefusals(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short.jsonl")
	writeGenesisMeasuresFile(t, short, "nomic-embed-text")
	for _, c := range []struct{ name, meas, want string }{
		{"a missing measures file", filepath.Join(dir, "none.jsonl"), "no such file"},
		{"a decided id not measured", short, "nomic-embed-text is pinned and not measured"},
	} {
		out := filepath.Join(dir, "out-"+strings.ReplaceAll(c.name, " ", "-"))
		if _, _, err := WriteMainnetGenesisModels(c.meas, out); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Errorf("%s: an output is written", c.name)
		}
	}
}

func syscallUmask(m int) int { return syscall.Umask(m) }
