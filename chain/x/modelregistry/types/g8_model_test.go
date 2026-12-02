package types_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The digest of a compute configuration is the SHA-256 of a versioned canonical encoding, one line per
// field. The vector is pinned in hex as computed by a separate implementation (Python, hashlib), and the
// encoding is written out here, so a change to either is seen.
func TestComputeDigestVector(t *testing.T) {
	c := types.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", Speculative: true, ParallelSlots: 4, ContextTokens: 8192}
	const encoding = "dendra-compute-v1\nengine=ollama-0.34.4\nkv_cache_type=q8_0\nspeculative=1\nparallel_slots=4\ncontext_tokens=8192\n"
	sum := sha256.Sum256([]byte(encoding))
	require.Equal(t, hex.EncodeToString(sum[:]), c.Digest(), "the digest is the SHA-256 of the canonical encoding")
	require.Equal(t, "41f8c3c0b1f3ccfee3923d1d4a21ca4c9022b2fb7ffe8469d5dc93ef60d2c902", c.Digest())

	off := c
	off.Speculative = false
	const offEncoding = "dendra-compute-v1\nengine=ollama-0.34.4\nkv_cache_type=q8_0\nspeculative=0\nparallel_slots=4\ncontext_tokens=8192\n"
	offSum := sha256.Sum256([]byte(offEncoding))
	require.Equal(t, hex.EncodeToString(offSum[:]), off.Digest(), "speculative off is written 0")
}

// Each field changes the digest on its own.
func TestComputeDigestFollowsEveryField(t *testing.T) {
	base := validCompute()
	seen := map[string]string{base.Digest(): "base"}
	for name, mutate := range map[string]func(*types.ComputeConfig){
		"engine":         func(c *types.ComputeConfig) { c.Engine = "llama.cpp-b4600" },
		"kv_cache_type":  func(c *types.ComputeConfig) { c.KvCacheType = "f16" },
		"speculative":    func(c *types.ComputeConfig) { c.Speculative = !c.Speculative },
		"parallel_slots": func(c *types.ComputeConfig) { c.ParallelSlots++ },
		"context_tokens": func(c *types.ComputeConfig) { c.ContextTokens++ },
	} {
		c := base
		mutate(&c)
		d := c.Digest()
		require.Regexp(t, `^[0-9a-f]{64}$`, d, name)
		other, dup := seen[d]
		require.False(t, dup, "%s gives the digest of %s", name, other)
		seen[d] = name
	}
}

// Each new rule of a record refused on its own, with its reason.
func TestG8ModelRefusals(t *testing.T) {
	require.NoError(t, validModel().ValidateBasic(), "the reference record must be valid")
	aux := types.Artifact{Path: "tokenizer.json", Sha256: hex64("c"), SizeBytes: 1, HfRepo: "org/model",
		HfRevision: strings.Repeat("b", 40), Role: types.ArtifactRole_ARTIFACT_ROLE_AUX, Format: "json"}
	asAdapter := func(m *types.Model) {
		m.Artifacts[0].Role = types.ArtifactRole_ARTIFACT_ROLE_ADAPTER
		m.BaseModelId = "llama3.1:8b-base"
	}
	asJudge := func(m *types.Model) {
		m.Kind, m.MinJobFeeUdndr, m.PriceOutPerMtokUdndr, m.PriceInPerMtokUdndr = types.ModelKind_MODEL_KIND_JUDGE, 0, 0, 0
	}
	const badRoot = "merkle_root must be 64 lowercase hex digits"
	cases := []struct {
		name   string
		mutate func(*types.Model)
		want   string
	}{
		{"weights without merkle_root", func(m *types.Model) { m.Artifacts[0].MerkleRoot = "" }, badRoot},
		{"weights merkle_root in upper case", func(m *types.Model) { m.Artifacts[0].MerkleRoot = hex64("D") }, badRoot},
		{"weights merkle_root short", func(m *types.Model) { m.Artifacts[0].MerkleRoot = strings.Repeat("d", 63) }, badRoot},
		{"weights merkle_root long", func(m *types.Model) { m.Artifacts[0].MerkleRoot = strings.Repeat("d", 65) }, badRoot},
		{"adapter without merkle_root", func(m *types.Model) { asAdapter(m); m.Artifacts[0].MerkleRoot = "" }, badRoot},
		{"adapter merkle_root not hex", func(m *types.Model) { asAdapter(m); m.Artifacts[0].MerkleRoot = hex64("g") }, badRoot},
		{"aux with a merkle_root", func(m *types.Model) { a := aux; a.MerkleRoot = hex64("e"); m.Artifacts = append(m.Artifacts, a) },
			"an aux artifact carries no merkle_root"},
		{"two artifacts with one merkle_root", func(m *types.Model) {
			a := m.Artifacts[0]
			a.Path, a.Sha256 = "part-2.gguf", hex64("c")
			m.Artifacts = append(m.Artifacts, a)
		}, "duplicate artifact merkle_root"},
		{"no compute configuration", func(m *types.Model) { m.Compute = types.ComputeConfig{} }, "compute configuration required"},
		{"a judge without compute configuration", func(m *types.Model) { asJudge(m); m.Compute = types.ComputeConfig{} },
			"compute configuration required"},
		{"an embedder without compute configuration", func(m *types.Model) {
			asJudge(m)
			m.Kind = types.ModelKind_MODEL_KIND_EMBEDDING
			m.Compute = types.ComputeConfig{}
		}, "compute configuration required"},
		{"engine outside engines", func(m *types.Model) { m.Compute.Engine = "llama.cpp-b4600" }, "is not one of the model's engines"},
		{"engine syntax", func(m *types.Model) { m.Compute.Engine = "Ollama" }, "compute: engine \"Ollama\" must match"},
		{"kv_cache_type empty", func(m *types.Model) { m.Compute.KvCacheType = "" }, "compute: kv_cache_type \"\" must match"},
		{"kv_cache_type with an equals sign", func(m *types.Model) { m.Compute.KvCacheType = "f16=1" }, "compute: kv_cache_type"},
		{"kv_cache_type with a newline", func(m *types.Model) { m.Compute.KvCacheType = "f16\nengine" }, "compute: kv_cache_type"},
		{"kv_cache_type too long", func(m *types.Model) { m.Compute.KvCacheType = strings.Repeat("q", 17) }, "compute: kv_cache_type"},
		{"parallel_slots zero", func(m *types.Model) { m.Compute.ParallelSlots = 0 }, "parallel_slots must be 1 to 64"},
		{"parallel_slots above the bound", func(m *types.Model) { m.Compute.ParallelSlots = types.MaxParallelSlots + 1 },
			"parallel_slots must be 1 to 64"},
		{"context_tokens zero", func(m *types.Model) { m.Compute.ContextTokens = 0 }, "context_tokens must be 1 to 1048576"},
		{"context_tokens above the bound", func(m *types.Model) { m.Compute.ContextTokens = types.MaxContextTokens + 1 },
			"context_tokens must be 1 to 1048576"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := validModel()
			m.Artifacts = append([]types.Artifact(nil), m.Artifacts...)
			tc.mutate(&m)
			require.ErrorContains(t, m.ValidateBasic(), tc.want)
		})
	}

	// The accepted shapes the new rules must not refuse.
	for name, mutate := range map[string]func(*types.Model){
		"an aux artifact without merkle_root": func(m *types.Model) { m.Artifacts = append(m.Artifacts, aux) },
		"an adapter with its merkle_root":     asAdapter,
		"a judge with its configuration":      asJudge,
		"the lowest bounds": func(m *types.Model) {
			m.Compute.ParallelSlots, m.Compute.ContextTokens, m.Compute.KvCacheType = types.MinParallelSlots, types.MinContextTokens, "f"
		},
		"the highest bounds": func(m *types.Model) {
			m.Compute.ParallelSlots, m.Compute.ContextTokens = types.MaxParallelSlots, types.MaxContextTokens
			m.Compute.KvCacheType = "q" + strings.Repeat("_", 15)
		},
		"the second of two engines": func(m *types.Model) {
			m.Engines = append(m.Engines, "llama.cpp-b4600")
			m.Compute.Engine = "llama.cpp-b4600"
		},
	} {
		m := validModel()
		m.Artifacts = append([]types.Artifact(nil), m.Artifacts...)
		mutate(&m)
		require.NoError(t, m.ValidateBasic(), name)
	}
	require.Equal(t, uint32(64), uint32(types.MaxParallelSlots))
	require.Equal(t, uint32(1<<20), uint32(types.MaxContextTokens))
}

// g8Model is validModel under its own id, with its own weights digest and merkle root.
func g8Model(id string, n int) types.Model {
	m := validModel()
	m.Id = id
	m.Artifacts = append([]types.Artifact(nil), m.Artifacts...)
	m.Artifacts[0].Sha256 = fmt.Sprintf("%064x", n)
	m.Artifacts[0].MerkleRoot = fmt.Sprintf("%064x", 1000+n)
	return m
}

// The genesis applies the record rules and the stricter uniqueness: weights and merkle roots are unique
// over the records that are not revoked and whose activity overlaps, a dated end not reached at the other's
// activation included (TestG8GenesisSharesWeightsOnlyOverDisjointActivity covers the bounds).
func TestG8GenesisRefusals(t *testing.T) {
	gs := func(models ...types.Model) types.GenesisState {
		return types.GenesisState{Params: types.DefaultParams(), Models: models}
	}
	require.NoError(t, gs(g8Model("a", 1), g8Model("b", 2)).Validate(), "control: two distinct models")

	noRoot := g8Model("a", 1)
	noRoot.Artifacts[0].MerkleRoot = ""
	auxRoot := g8Model("a", 1)
	auxRoot.Artifacts = append(auxRoot.Artifacts, types.Artifact{Path: "tokenizer.json", Sha256: hex64("c"), SizeBytes: 1,
		HfRepo: "org/model", HfRevision: strings.Repeat("b", 40), Role: types.ArtifactRole_ARTIFACT_ROLE_AUX, Format: "json",
		MerkleRoot: hex64("e")})
	noCompute := g8Model("a", 1)
	noCompute.Compute = types.ComputeConfig{}
	strayEngine := g8Model("a", 1)
	strayEngine.Compute.Engine = "stray-engine-0.6.0"

	ended := g8Model("a", 1)
	ended.SunsetHeight = ended.ActivateHeight + 10
	sameWeights := g8Model("b", 2)
	sameWeights.Artifacts[0].Sha256 = ended.Artifacts[0].Sha256
	sameRoot := g8Model("b", 2)
	sameRoot.Artifacts[0].MerkleRoot = ended.Artifacts[0].MerkleRoot
	live := g8Model("a", 1)

	for _, tc := range []struct {
		name   string
		models []types.Model
		want   string
	}{
		{"weights without merkle_root", []types.Model{noRoot}, "merkle_root must be 64 lowercase hex digits"},
		{"an aux artifact with a merkle_root", []types.Model{auxRoot}, "an aux artifact carries no merkle_root"},
		{"no compute configuration", []types.Model{noCompute}, "compute configuration required"},
		{"an engine outside engines", []types.Model{strayEngine}, "is not one of the model's engines"},
		{"the same weights as a record whose dated end overlaps", []types.Model{ended, sameWeights}, "carry the same weights"},
		{"the same weights as a live record", []types.Model{live, sameWeights}, "carry the same weights"},
		{"the same merkle root as a record whose dated end overlaps", []types.Model{ended, sameRoot}, "carry the same merkle root"},
		{"the same merkle root as a live record", []types.Model{live, sameRoot}, "carry the same merkle root"},
	} {
		require.ErrorContains(t, gs(tc.models...).Validate(), tc.want, tc.name)
	}

	// A revoked record frees its weights and its root from its revocation on: the second record activates
	// at the revocation height, as RegisterModel lets it (the revoked record is no longer declarable).
	revoked := g8Model("a", 1)
	revoked.RevokedHeight = revoked.ActivateHeight + 5
	afterWeights, afterRoot := sameWeights, sameRoot
	afterWeights.ActivateHeight, afterRoot.ActivateHeight = revoked.RevokedHeight, revoked.RevokedHeight
	require.NoError(t, gs(revoked, afterWeights).Validate(), "a revoked record frees its weights")
	require.NoError(t, gs(revoked, afterRoot).Validate(), "a revoked record frees its merkle root")
}

// R1 of the consensus review: a revocation ends a record's activity like a dated end, the earlier of the
// two, and a revoked record stays in the overlap rule. A genesis with x revoked at 1000 and y on the same
// weights, both active from 1, was accepted though both are active at 500.
func TestG8GenesisRevokedRecordStaysInTheOverlap(t *testing.T) {
	span := func(m types.Model, from, until, revoked int64) types.Model {
		m.ActivateHeight, m.SunsetHeight, m.RevokedHeight = from, until, revoked
		return m
	}
	cases := []struct {
		name    string
		x, y    [3]int64 // activate, sunset, revoked
		overlap bool
	}{
		{"x revoked at 1000, y from 1 (R1)", [3]int64{1, 0, 1000}, [3]int64{1, 0, 0}, true},
		{"y activates at the revocation of x", [3]int64{1, 0, 1000}, [3]int64{1000, 0, 0}, false},
		{"y activates one block before the revocation of x", [3]int64{1, 0, 1000}, [3]int64{999, 0, 0}, true},
		{"the revocation before the dated end ends x", [3]int64{1, 2000, 1000}, [3]int64{1000, 0, 0}, false},
		{"the dated end before the revocation ends x", [3]int64{1, 800, 1000}, [3]int64{800, 0, 0}, false},
		{"the dated end before the revocation, y one block early", [3]int64{1, 800, 1000}, [3]int64{799, 0, 0}, true},
		{"x revoked before its activation is never active", [3]int64{500, 0, 300}, [3]int64{100, 0, 0}, false},
		{"both revoked, overlapping before their revocations", [3]int64{1, 0, 600}, [3]int64{100, 0, 700}, true},
		{"both revoked, y after the revocation of x", [3]int64{1, 0, 600}, [3]int64{600, 0, 700}, false},
	}
	for _, tc := range cases {
		for _, field := range []string{"weights", "merkle root"} {
			x := span(g8Model("x", 1), tc.x[0], tc.x[1], tc.x[2])
			y := span(g8Model("y", 2), tc.y[0], tc.y[1], tc.y[2])
			if field == "weights" {
				y.Artifacts[0].Sha256 = x.Artifacts[0].Sha256
			} else {
				y.Artifacts[0].MerkleRoot = x.Artifacts[0].MerkleRoot
			}
			for _, order := range [][]types.Model{{x, y}, {y, x}} {
				err := types.GenesisState{Params: types.DefaultParams(), Models: order}.Validate()
				if tc.overlap {
					require.ErrorContains(t, err, "carry the same "+field, "%s, %s, %s first", tc.name, field, order[0].Id)
				} else {
					require.NoError(t, err, "%s, %s, %s first", tc.name, field, order[0].Id)
				}
			}
		}
	}
	// The case of the review, as written there: both active at 500 on one artifact.
	x, y := span(g8Model("x", 1), 1, 0, 1000), span(g8Model("y", 2), 1, 0, 0)
	y.Artifacts[0].Sha256 = x.Artifacts[0].Sha256
	require.True(t, x.ActiveAt(500) && y.ActiveAt(500), "premise: both active at 500")
	require.ErrorContains(t, types.GenesisState{Params: types.DefaultParams(), Models: []types.Model{x, y}}.Validate(),
		"overlapping activity")
}

// Two records that are not revoked share weights, or a merkle root, only if their activity never
// overlaps: [activate_height, sunset_height), a sunset of 0 being no end. That is exactly what
// RegisterModel lets the messages build (the second record is admitted once the first can no longer be
// declared, so after its end), and a future end that overlaps stays refused (N5 of the review of S8).
// Each case runs on the weights and on the root, in both orders of the records.
func TestG8GenesisSharesWeightsOnlyOverDisjointActivity(t *testing.T) {
	span := func(m types.Model, from, until int64) types.Model {
		m.ActivateHeight, m.SunsetHeight = from, until
		return m
	}
	cases := []struct {
		name          string
		aFrom, aUntil int64
		bFrom, bUntil int64
		overlap       bool
	}{
		{"the second activates at the end of the first", 100, 300, 300, 0, false},
		{"the second activates one block before the end of the first", 100, 300, 299, 0, true},
		{"the second ends at the activation of the first", 100, 0, 50, 100, false},
		{"the second ends one block after the activation of the first", 100, 0, 50, 101, true},
		{"no end: the first never stops", 100, 0, 1_000_000, 0, true},
		{"no end on the first, the second ends before it starts", 100, 0, 1, 50, false},
		{"a future end that overlaps (N5)", 100, 1000, 100, 0, true},
		{"two dated ends that overlap", 100, 1000, 999, 2000, true},
		{"two dated ends that touch", 100, 1000, 1000, 2000, false},
	}
	for _, tc := range cases {
		for _, field := range []string{"weights", "merkle root"} {
			a := span(g8Model("a", 1), tc.aFrom, tc.aUntil)
			b := span(g8Model("b", 2), tc.bFrom, tc.bUntil)
			if field == "weights" {
				b.Artifacts[0].Sha256 = a.Artifacts[0].Sha256
			} else {
				b.Artifacts[0].MerkleRoot = a.Artifacts[0].MerkleRoot
			}
			for _, order := range [][]types.Model{{a, b}, {b, a}} {
				err := types.GenesisState{Params: types.DefaultParams(), Models: order}.Validate()
				if tc.overlap {
					require.ErrorContains(t, err, "carry the same "+field, "%s, %s, %s first", tc.name, field, order[0].Id)
				} else {
					require.NoError(t, err, "%s, %s, %s first", tc.name, field, order[0].Id)
				}
			}
		}
	}

	// Three records on the same weights: the third is compared with every earlier one, not with the last.
	for _, field := range []string{"weights", "merkle root"} {
		a := span(g8Model("a", 1), 100, 300)
		b := span(g8Model("b", 2), 500, 700)
		c := span(g8Model("c", 3), 150, 250)
		for _, m := range []*types.Model{&b, &c} {
			if field == "weights" {
				m.Artifacts[0].Sha256 = a.Artifacts[0].Sha256
			} else {
				m.Artifacts[0].MerkleRoot = a.Artifacts[0].MerkleRoot
			}
		}
		require.NoError(t, types.GenesisState{Params: types.DefaultParams(), Models: []types.Model{a, b}}.Validate(), field)
		err := types.GenesisState{Params: types.DefaultParams(), Models: []types.Model{a, b, c}}.Validate()
		require.ErrorContains(t, err, "genesis models a and c carry the same "+field, "c overlaps a, not b")
	}
}
