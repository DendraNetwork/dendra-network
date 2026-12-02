package models

import (
	"strings"
	"testing"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func record(t *testing.T, s string) wire.Object {
	t.Helper()
	d, err := wire.Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

var (
	hexA = strings.Repeat("a", 64)
	hexB = strings.Repeat("b", 64)
	hexC = strings.Repeat("c", 64)
)

// A whole record, as dendrad prints it (enums by name, uint64 as strings, uint32 as numbers), is read field by
// field; the same record with its enums as numbers reads the same.
func TestReadFicheReadsTheWholeRecord(t *testing.T) {
	named := `{"id":"text-a","kind":"MODEL_KIND_TEXT","min_mem_mb":"8192","engines":["ollama-0.34.4","llama.cpp-b4600"],
"compute":{"engine":"ollama-0.34.4","kv_cache_type":"q8_0","parallel_slots":4,"context_tokens":8192},
"artifacts":[{"path":"model.gguf","sha256":"` + hexA + `","size_bytes":"4096","role":"ARTIFACT_ROLE_WEIGHTS","merkle_root":"` + hexB + `"},
{"path":"tokenizer.json","sha256":"` + hexC + `","size_bytes":"10","role":"ARTIFACT_ROLE_AUX"}]}`
	numbered := `{"id":"text-a","kind":1,"minMemMb":"8192","engines":["ollama-0.34.4","llama.cpp-b4600"],
"compute":{"engine":"ollama-0.34.4","kvCacheType":"q8_0","parallelSlots":"4","contextTokens":"8192","speculative":false},
"artifacts":[{"path":"model.gguf","sha256":"` + hexA + `","sizeBytes":4096,"role":1,"merkleRoot":"` + hexB + `"},
{"path":"tokenizer.json","sha256":"` + hexC + `","sizeBytes":"10","role":3}]}`
	for name, s := range map[string]string{"named": named, "numbered": numbered} {
		f := ReadFiche(record(t, s))
		if f.Unreadable != "" {
			t.Fatalf("%s: unreadable: %s", name, f.Unreadable)
		}
		want := modelregistrytypes.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", ParallelSlots: 4, ContextTokens: 8192}
		if f.Kind != modelregistrytypes.ModelKind_MODEL_KIND_TEXT || f.MinMemMB != 8192 || f.Compute != want ||
			strings.Join(f.Engines, ",") != "ollama-0.34.4,llama.cpp-b4600" {
			t.Fatalf("%s: %+v", name, f)
		}
		p := f.Payload()
		if len(f.Artifacts) != 2 || len(p) != 1 || p[0].Sha256 != hexA || p[0].SizeBytes != 4096 || p[0].MerkleRoot != hexB ||
			p[0].Role != modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS || p[0].Path != "model.gguf" {
			t.Fatalf("%s: artifacts %+v", name, f.Artifacts)
		}
	}
}

// Rule of zero: a field the record omits is the zero of its type, which proto3 leaves out of the JSON.
func TestReadFicheAbsentFieldsAreZero(t *testing.T) {
	f := ReadFiche(record(t, `{"id":"old"}`))
	if f.Unreadable != "" || f.Kind != 0 || f.MinMemMB != 0 || len(f.Engines) != 0 || f.HasCompute() || len(f.Artifacts) != 0 {
		t.Fatalf("%+v", f)
	}
}

// An enum this kit does not know, by name or by number, refuses the record: a role it cannot place could be the
// weights it should check.
func TestReadFicheRefusesAnUnknownEnum(t *testing.T) {
	art := func(role string) string {
		return `{"id":"m","artifacts":[{"path":"w","sha256":"` + hexA + `","size_bytes":"1","role":` + role + `,"merkle_root":"` + hexB + `"}]}`
	}
	for name, s := range map[string]string{
		"kind name":   `{"id":"m","kind":"MODEL_KIND_VIDEO"}`,
		"kind number": `{"id":"m","kind":9}`,
		"kind type":   `{"id":"m","kind":true}`,
		"role name":   art(`"ARTIFACT_ROLE_LORA"`),
		"role number": art(`7`),
		"role absent": `{"id":"m","artifacts":[{"path":"w","sha256":"` + hexA + `","size_bytes":"1","merkle_root":"` + hexB + `"}]}`,
	} {
		if f := ReadFiche(record(t, s)); f.Unreadable == "" {
			t.Errorf("%s: read as %+v", name, f)
		}
	}
}

// A compute configuration or a weights artifact that does not read refuses the record: no default stands in
// for a criterion the kit checks.
func TestReadFicheRefusesAnUnreadableComputeOrWeights(t *testing.T) {
	weights := func(fields string) string {
		return `{"id":"m","artifacts":[{"path":"w","role":"ARTIFACT_ROLE_WEIGHTS",` + fields + `}]}`
	}
	for name, s := range map[string]string{
		"compute type":     `{"id":"m","compute":"ollama"}`,
		"engine type":      `{"id":"m","compute":{"engine":5}}`,
		"slots text":       `{"id":"m","compute":{"engine":"ollama-1","parallel_slots":"four"}}`,
		"slots too big":    `{"id":"m","compute":{"engine":"ollama-1","parallel_slots":"4294967296"}}`,
		"speculative text": `{"id":"m","compute":{"engine":"ollama-1","speculative":"yes"}}`,
		"engines type":     `{"id":"m","engines":"ollama-1"}`,
		"artifacts type":   `{"id":"m","artifacts":{"path":"w"}}`,
		"sha256 not hex":   weights(`"sha256":"xyz","size_bytes":"1","merkle_root":"` + hexB + `"`),
		"sha256 upper":     weights(`"sha256":"` + strings.ToUpper(hexA) + `","size_bytes":"1","merkle_root":"` + hexB + `"`),
		"merkle not hex":   weights(`"sha256":"` + hexA + `","size_bytes":"1","merkle_root":"xyz"`),
		"merkle upper":     weights(`"sha256":"` + hexA + `","size_bytes":"1","merkle_root":"` + strings.ToUpper(hexB) + `"`),
		"merkle type":      weights(`"sha256":"` + hexA + `","size_bytes":"1","merkle_root":7`),
		"size zero":        weights(`"sha256":"` + hexA + `","size_bytes":"0","merkle_root":"` + hexB + `"`),
		"size text":        weights(`"sha256":"` + hexA + `","size_bytes":"big","merkle_root":"` + hexB + `"`),
		"min mem text":     `{"id":"m","min_mem_mb":"lots"}`,
	} {
		if f := ReadFiche(record(t, s)); f.Unreadable == "" {
			t.Errorf("%s: read as %+v", name, f)
		}
	}
}

// ReadRegistry keeps the record of every model, which the serve gate reads.
func TestReadRegistryKeepsTheRecord(t *testing.T) {
	f := world()
	f.models = `{"models":[{"id":"text-a","activate_height":"10","kind":"MODEL_KIND_TEXT","min_mem_mb":"512",
"compute":{"engine":"ollama-0.34.4","kv_cache_type":"f16","parallel_slots":1,"context_tokens":4096}},
{"id":"judge-1","kind":"MODEL_KIND_JUDGE","activate_height":"10"},{"id":"nomic-embed-text","activate_height":"10"}]}`
	r := reg(t, f)
	if m := r.Models["text-a"]; m.Fiche.MinMemMB != 512 || m.Fiche.Compute.ContextTokens != 4096 || m.Judge {
		t.Fatalf("%+v", m)
	}
	if !r.Models["judge-1"].Judge || r.Models["judge-1"].Fiche.Kind != modelregistrytypes.ModelKind_MODEL_KIND_JUDGE {
		t.Fatalf("%+v", r.Models["judge-1"])
	}
}

// A record of a chain before G8 (proto/dendra/modelregistry/v1/model.proto without merkle_root nor compute)
// reads whole: the missing root is "", which the serve gate takes as unknown, not as an unreadable record.
func TestReadFicheBeforeG8(t *testing.T) {
	pre := `{"id":"judge-1","kind":"MODEL_KIND_JUDGE","engines":["ollama-0.34.4"],` +
		`"artifacts":[{"path":"j.gguf","role":"ARTIFACT_ROLE_WEIGHTS","sha256":"` + hexA + `","size_bytes":"100"}]}`
	f := ReadFiche(record(t, pre))
	p := f.Payload()
	if f.Unreadable != "" || f.Kind != modelregistrytypes.ModelKind_MODEL_KIND_JUDGE || f.HasCompute() ||
		len(p) != 1 || p[0].Sha256 != hexA || p[0].SizeBytes != 100 || p[0].MerkleRoot != "" {
		t.Fatalf("%+v", f)
	}
}

// A record present and malformed is unreadable, but its kind, read first, is kept: the registry still knows a
// judge whose compute configuration this kit cannot read (and the gate refuses to serve it).
func TestReadRegistryKnowsAnUnreadableJudge(t *testing.T) {
	f := world()
	f.models = `{"models":[{"id":"text-a","activate_height":"10"},` +
		`{"id":"judge-1","kind":"MODEL_KIND_JUDGE","activate_height":"10","compute":{"engine":"ollama-0.34.4","parallel_slots":"four"}},` +
		`{"id":"nomic-embed-text","activate_height":"10"}]}`
	r := reg(t, f)
	if m := r.Models["judge-1"]; m.Fiche.Unreadable == "" || !m.Judge || r.Judge != "judge-1" {
		t.Fatalf("%+v, judge in force %q", m, r.Judge)
	}
}
