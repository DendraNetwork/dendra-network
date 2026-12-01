package types_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// Benches from the independent mutation pass of G8: each one kills a mutation that the rest of the suite
// let survive.

// A 40-hex merkle_root (the length of a revision) is refused on a weights artifact.
func TestG8RootOfFortyHexRefused(t *testing.T) {
	m := validModel()
	m.Artifacts = append([]types.Artifact(nil), m.Artifacts...)
	m.Artifacts[0].MerkleRoot = strings.Repeat("d", 40)
	require.ErrorContains(t, m.ValidateBasic(), "merkle_root must be 64 lowercase hex digits")
}

// compute.engine must equal one of the engines, not be a prefix of one.
func TestG8EnginePrefixRefused(t *testing.T) {
	m := validModel()
	m.Engines = []string{"llama.cpp-b4600"}
	m.Compute.Engine = "llama.cpp"
	require.ErrorContains(t, m.ValidateBasic(), "is not one of the model's engines")
}

func g8AdapterOf(id string, n int, base string) types.Model {
	m := g8Model(id, n)
	m.Artifacts[0].Role = types.ArtifactRole_ARTIFACT_ROLE_ADAPTER
	m.BaseModelId = base
	return m
}

// Two adapter records with distinct digests and one merkle root, live together, are refused at genesis.
func TestG8GenesisSameAdapterRootRefused(t *testing.T) {
	base := g8Model("base", 9)
	x := g8AdapterOf("x", 1, "base")
	y := g8AdapterOf("y", 2, "base")
	gs := func(ms ...types.Model) types.GenesisState {
		return types.GenesisState{Params: types.DefaultParams(), Models: ms}
	}
	require.NoError(t, gs(base, x, y).Validate(), "control: distinct adapter roots")
	y.Artifacts[0].MerkleRoot = x.Artifacts[0].MerkleRoot
	require.ErrorContains(t, gs(base, x, y).Validate(), "carry the same merkle root")
}

// Two live records, each with its own aux artifact (no merkle_root), load together: an aux carries no root,
// so two empty roots are not a shared one.
func TestG8GenesisTwoRecordsWithAuxLoad(t *testing.T) {
	aux := func(c string) types.Artifact {
		return types.Artifact{Path: "tokenizer.json", Sha256: hex64(c), SizeBytes: 1, HfRepo: "org/model",
			HfRevision: strings.Repeat("b", 40), Role: types.ArtifactRole_ARTIFACT_ROLE_AUX, Format: "json"}
	}
	a, b := g8Model("a", 1), g8Model("b", 2)
	a.Artifacts = append(a.Artifacts, aux("c"))
	b.Artifacts = append(b.Artifacts, aux("e"))
	require.NoError(t, types.GenesisState{Params: types.DefaultParams(), Models: []types.Model{a, b}}.Validate())
}

// An end of 0 is no end at all, past any height: two open-ended records on the same weights that activate
// past 2^31 overlap and are refused.
func TestG8OpenEndedRecordsPastInt32Overlap(t *testing.T) {
	a, b := g8Model("a", 1), g8Model("b", 2)
	b.Artifacts[0].Sha256 = a.Artifacts[0].Sha256
	a.ActivateHeight, b.ActivateHeight = 1<<40, 1<<40+1
	require.ErrorContains(t, types.GenesisState{Params: types.DefaultParams(), Models: []types.Model{a, b}}.Validate(), "carry the same weights")
}
