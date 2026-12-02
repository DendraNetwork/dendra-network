package types_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

func hex64(c string) string { return strings.Repeat(c, 64) }

func validCompute() types.ComputeConfig {
	return types.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", Speculative: false, ParallelSlots: 4, ContextTokens: 8192}
}

func validModel() types.Model {
	return types.Model{
		Id: "llama3.1:8b-instruct-q4_K_M", Kind: types.ModelKind_MODEL_KIND_TEXT, ParamCount: 8_030_000_000,
		MinMemMb: 8192, ActivateHeight: 100, Engines: []string{"ollama-0.34.4"}, License: "llama3.1",
		MinJobFeeUdndr: 1000, PriceOutPerMtokUdndr: 2000, PriceInPerMtokUdndr: 500,
		Artifacts: []types.Artifact{{
			Path: "Meta-Llama-3.1-8B-Instruct-Q4_K_M.gguf", Sha256: hex64("a"), SizeBytes: 4_920_000_000,
			HfRepo: "bartowski/Meta-Llama-3.1-8B-Instruct-GGUF", HfRevision: strings.Repeat("b", 40),
			Role: types.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, Format: "gguf", MerkleRoot: hex64("d"),
		}},
		Compute: validCompute(),
	}
}

// tooManyArtifacts gives the record MaxArtifacts+1 artifacts, each valid and distinct, so that only the
// count can refuse it.
func tooManyArtifacts(m *types.Model) {
	base := m.Artifacts[0]
	m.Artifacts = nil
	for i := 0; i <= types.MaxArtifacts; i++ {
		a := base
		a.Path = fmt.Sprintf("part-%02d.gguf", i)
		a.Sha256 = fmt.Sprintf("%064x", i+1)
		a.MerkleRoot = fmt.Sprintf("%064x", 1000+i)
		m.Artifacts = append(m.Artifacts, a)
	}
}

// Every bound of a model record, removed one at a time: each case must be refused on its own, so that
// one bound cannot hide the absence of another.
func TestValidateModelBounds(t *testing.T) {
	require.NoError(t, validModel().ValidateBasic(), "the reference record must be valid")

	adapter := func(m *types.Model) {
		m.Artifacts[0].Role = types.ArtifactRole_ARTIFACT_ROLE_ADAPTER
	}
	// inputOnly makes the record a model of kind k that carries only its input price.
	inputOnly := func(k types.ModelKind) func(*types.Model) {
		return func(m *types.Model) { m.Kind, m.MinJobFeeUdndr, m.PriceOutPerMtokUdndr = k, 0, 0 }
	}
	cases := map[string]func(*types.Model){
		"empty id":                  func(m *types.Model) { m.Id = "" },
		"id too long":               func(m *types.Model) { m.Id = strings.Repeat("a", types.MaxModelIdLen+1) },
		"id with a blank":           func(m *types.Model) { m.Id = "llama 3" },
		"id starting with a dot":    func(m *types.Model) { m.Id = ".llama" },
		"kind unspecified":          func(m *types.Model) { m.Kind = types.ModelKind_MODEL_KIND_UNSPECIFIED },
		"kind unknown":              func(m *types.Model) { m.Kind = types.ModelKind(9) },
		"param_count zero":          func(m *types.Model) { m.ParamCount = 0 },
		"min_mem_mb zero":           func(m *types.Model) { m.MinMemMb = 0 },
		"no artifact":               func(m *types.Model) { m.Artifacts = nil },
		"too many artifacts":        tooManyArtifacts,
		"only an aux artifact":      func(m *types.Model) { m.Artifacts[0].Role = types.ArtifactRole_ARTIFACT_ROLE_AUX },
		"role unspecified":          func(m *types.Model) { m.Artifacts[0].Role = types.ArtifactRole_ARTIFACT_ROLE_UNSPECIFIED },
		"adapter without base":      adapter,
		"base without adapter":      func(m *types.Model) { m.BaseModelId = "llama3.1:8b" },
		"sha256 short":              func(m *types.Model) { m.Artifacts[0].Sha256 = strings.Repeat("a", 63) },
		"sha256 upper case":         func(m *types.Model) { m.Artifacts[0].Sha256 = hex64("A") },
		"hf_revision is a branch":   func(m *types.Model) { m.Artifacts[0].HfRevision = "main" },
		"hf_revision short":         func(m *types.Model) { m.Artifacts[0].HfRevision = strings.Repeat("b", 39) },
		"hf_repo without org":       func(m *types.Model) { m.Artifacts[0].HfRepo = "Llama-GGUF" },
		"hf_repo too long":          func(m *types.Model) { m.Artifacts[0].HfRepo = "o/" + strings.Repeat("n", types.MaxHfRepoLen) },
		"size zero":                 func(m *types.Model) { m.Artifacts[0].SizeBytes = 0 },
		"absolute path":             func(m *types.Model) { m.Artifacts[0].Path = "/etc/passwd" },
		"path escaping":             func(m *types.Model) { m.Artifacts[0].Path = "a/../../b" },
		"path too long":             func(m *types.Model) { m.Artifacts[0].Path = strings.Repeat("p", types.MaxArtifactPathLen+1) },
		"format empty":              func(m *types.Model) { m.Artifacts[0].Format = "" },
		"duplicate path":            func(m *types.Model) { a := m.Artifacts[0]; a.Sha256 = hex64("c"); m.Artifacts = append(m.Artifacts, a) },
		"duplicate sha256":          func(m *types.Model) { a := m.Artifacts[0]; a.Path = "other.gguf"; m.Artifacts = append(m.Artifacts, a) },
		"replaces itself":           func(m *types.Model) { m.Replaces = m.Id },
		"activate_height zero":      func(m *types.Model) { m.ActivateHeight = 0 },
		"sunset before activation":  func(m *types.Model) { m.SunsetHeight = m.ActivateHeight },
		"negative revoked_height":   func(m *types.Model) { m.RevokedHeight = -1 },
		"no engine":                 func(m *types.Model) { m.Engines = nil },
		"too many engines":          func(m *types.Model) { m.Engines = []string{"a", "b", "c", "d", "e"} },
		"engine upper case":         func(m *types.Model) { m.Engines = []string{"Ollama"} },
		"duplicate engine":          func(m *types.Model) { m.Engines = []string{"ollama", "ollama"} },
		"work model without fee":    func(m *types.Model) { m.MinJobFeeUdndr = 0 },
		"work model without price":  func(m *types.Model) { m.PriceOutPerMtokUdndr = 0 },
		"work model without input":  func(m *types.Model) { m.PriceInPerMtokUdndr = 0 },
		"input above output":        func(m *types.Model) { m.PriceInPerMtokUdndr = m.PriceOutPerMtokUdndr + 1 },
		"judge with a price":        func(m *types.Model) { m.Kind = types.ModelKind_MODEL_KIND_JUDGE },
		"judge with input price":    inputOnly(types.ModelKind_MODEL_KIND_JUDGE),
		"embedder with input":       inputOnly(types.ModelKind_MODEL_KIND_EMBEDDING),
		"license empty":             func(m *types.Model) { m.License = "" },
		"license too long":          func(m *types.Model) { m.License = strings.Repeat("l", types.MaxLicenseLen+1) },
		"license surrounded blanks": func(m *types.Model) { m.License = " mit" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			m := validModel()
			m.Artifacts = append([]types.Artifact(nil), m.Artifacts...)
			mutate(&m)
			require.Error(t, m.ValidateBasic())
		})
	}

	// The accepted shapes the bounds must not refuse: a judge without price, an input price equal to the
	// output price, a LoRA adapter on a base.
	judge := validModel()
	judge.Kind, judge.MinJobFeeUdndr, judge.PriceOutPerMtokUdndr, judge.PriceInPerMtokUdndr = types.ModelKind_MODEL_KIND_JUDGE, 0, 0, 0
	require.NoError(t, judge.ValidateBasic())
	flat := validModel()
	flat.PriceInPerMtokUdndr = flat.PriceOutPerMtokUdndr
	require.NoError(t, flat.ValidateBasic())
	lora := validModel()
	lora.Artifacts[0].Role = types.ArtifactRole_ARTIFACT_ROLE_ADAPTER
	lora.BaseModelId = "llama3.1:8b-base"
	require.NoError(t, lora.ValidateBasic())
}

// A model is active from its activation height, until its sunset or its revocation, exclusive.
func TestModelActiveAtHeights(t *testing.T) {
	m := validModel()
	m.ActivateHeight, m.SunsetHeight = 100, 200
	require.False(t, m.ActiveAt(99))
	require.True(t, m.ActiveAt(100))
	require.True(t, m.ActiveAt(199))
	require.False(t, m.ActiveAt(200))
	m.SunsetHeight, m.RevokedHeight = 0, 150
	require.True(t, m.ActiveAt(149))
	require.False(t, m.ActiveAt(150))
}

// A job anchored before a sunset stays usable after it; a revocation reaches every job, even one
// anchored before it.
func TestUsableForJobKeepsSunsetJobsAndStopsRevoked(t *testing.T) {
	m := validModel()
	m.ActivateHeight, m.SunsetHeight = 100, 200
	require.True(t, m.UsableForJobAt(150), "a job anchored at 150 finishes on its model after the sunset at 200")
	require.False(t, m.UsableForJobAt(200), "no job is anchored at or after the sunset")
	m.RevokedHeight = 300
	require.False(t, m.UsableForJobAt(150), "a revocation stops the jobs in flight")
}

// WeightsMatch: the sha256 of a weights or adapter artifact, case ignored; never an aux file, never empty.
func TestWeightsMatchOnlyPayloadArtifacts(t *testing.T) {
	m := validModel()
	m.Artifacts = append(m.Artifacts, types.Artifact{
		Path: "tokenizer.json", Sha256: hex64("c"), SizeBytes: 1, HfRepo: "org/model",
		HfRevision: strings.Repeat("b", 40), Role: types.ArtifactRole_ARTIFACT_ROLE_AUX, Format: "json",
	})
	require.True(t, m.WeightsMatch(hex64("a")))
	require.True(t, m.WeightsMatch(hex64("A")))
	require.False(t, m.WeightsMatch(hex64("c")), "an aux file is not the model served")
	require.False(t, m.WeightsMatch(""))
}
