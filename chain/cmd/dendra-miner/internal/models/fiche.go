package models

import (
	"fmt"
	"math"
	"regexp"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The record of a model, as the kit reads it from `query modelregistry models --output json`: what it needs to
// decide whether this machine can serve the model (the serve gate, serve.go) and, later, whether it fits
// (min_mem_mb, kind). The shapes are the chain's (proto/dendra/modelregistry/v1/model.proto: kind, min_mem_mb 11,
// artifacts 12, engines 18, compute 23), read through x/modelregistry/types so that a field means one thing on
// both sides.
//
// Rule of zero: a field the record omits is the zero of its type, which proto3 leaves out of the JSON; a record of
// a chain before G8 has neither compute nor merkle_root, and the gate takes what it cannot check as unknown. A
// field present and unreadable is never a default: an enum this kit does not know, a compute configuration or a
// weights artifact that does not read makes the record Unreadable, and the gate serves no Unreadable model. The
// kind, read first, is kept on an Unreadable record, so that the registry still knows its judge.

// Artifact is one file of a model.
type Artifact struct {
	Path       string
	Role       modelregistrytypes.ArtifactRole
	Sha256     string
	SizeBytes  uint64
	MerkleRoot string
}

// Fiche is what the kit reads of one registry record.
type Fiche struct {
	Kind      modelregistrytypes.ModelKind
	MinMemMB  uint64
	Engines   []string
	Compute   modelregistrytypes.ComputeConfig
	Artifacts []Artifact
	// Unreadable says why the record cannot be read whole; "" for a record read whole.
	Unreadable string
}

// HasCompute reports whether the record carries a compute configuration (a record of a chain before G8 has none).
func (f Fiche) HasCompute() bool { return f.Compute != (modelregistrytypes.ComputeConfig{}) }

// Payload is the weights and adapter artifacts, the files a commit's weights_hash can name
// (x/modelregistry/types/model.go::Model.WeightsMatch).
func (f Fiche) Payload() []Artifact {
	var out []Artifact
	for _, a := range f.Artifacts {
		if a.Role == modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS || a.Role == modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_ADAPTER {
			out = append(out, a)
		}
	}
	return out
}

// lowerHex64 is a sha256 digest or a weights merkle root as the chain stores them (model.go::sha256Re).
var lowerHex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// enumOf reads an enum printed by name or by number; absent is the zero value. ok is false for a name or a
// number the generated code does not hold, or a value of another type.
func enumOf(v any, byName map[string]int32, byNumber map[int32]string) (int32, bool) {
	if v == nil {
		return 0, true
	}
	if s, isText := v.(string); isText {
		if n, known := byName[s]; known {
			return n, true
		}
	}
	n, isNumber := wire.UintValue(v)
	if !isNumber || n > math.MaxInt32 {
		return 0, false
	}
	if _, known := byNumber[int32(n)]; !known {
		return 0, false
	}
	return int32(n), true
}

// textOf reads a string field; absent is "".
func textOf(d wire.Object, snake, camel string) (string, bool) {
	v := field(d, snake, camel)
	if v == nil {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

// uintOf reads an unsigned field bounded by limit; absent is 0.
func uintOf(d wire.Object, snake, camel string, limit uint64) (uint64, bool) {
	v := field(d, snake, camel)
	if v == nil {
		return 0, true
	}
	n, ok := wire.UintValue(v)
	return n, ok && n <= limit
}

// uint32Of is uintOf for a field of 32 bits: a value above math.MaxUint32 is not read, never truncated.
func uint32Of(d wire.Object, snake, camel string) (uint32, bool) {
	n, ok := uintOf(d, snake, camel, math.MaxUint32)
	if !ok || n > math.MaxUint32 {
		return 0, false
	}
	return uint32(n), true
}

// ReadFiche reads one record of `query modelregistry models`.
func ReadFiche(m wire.Object) Fiche {
	var f Fiche
	bad := func(format string, args ...any) Fiche {
		return Fiche{Kind: f.Kind, Unreadable: fmt.Sprintf(format, args...)}
	}
	kind, ok := enumOf(m["kind"], modelregistrytypes.ModelKind_value, modelregistrytypes.ModelKind_name)
	if !ok {
		return bad("kind %v is not one this kit knows", m["kind"])
	}
	f.Kind = modelregistrytypes.ModelKind(kind)
	if f.MinMemMB, ok = uintOf(m, "min_mem_mb", "minMemMb", math.MaxUint64); !ok {
		return bad("min_mem_mb %v is not a whole number", field(m, "min_mem_mb", "minMemMb"))
	}
	if raw := m["engines"]; raw != nil {
		list, isList := raw.([]any)
		if !isList {
			return bad("engines is not a list")
		}
		for _, e := range list {
			s, isText := e.(string)
			if !isText {
				return bad("an engine is not a name: %v", e)
			}
			f.Engines = append(f.Engines, s)
		}
	}
	if raw := m["compute"]; raw != nil {
		c := wire.Obj(raw)
		if c == nil {
			return bad("compute is not an object")
		}
		if f.Compute.Engine, ok = textOf(c, "engine", "engine"); !ok {
			return bad("compute.engine is not a name")
		}
		if f.Compute.KvCacheType, ok = textOf(c, "kv_cache_type", "kvCacheType"); !ok {
			return bad("compute.kv_cache_type is not a name")
		}
		switch s := c["speculative"].(type) {
		case nil:
		case bool:
			f.Compute.Speculative = s
		default:
			return bad("compute.speculative is not true or false")
		}
		slots, slotsOK := uint32Of(c, "parallel_slots", "parallelSlots")
		context, contextOK := uint32Of(c, "context_tokens", "contextTokens")
		if !slotsOK || !contextOK {
			return bad("compute.parallel_slots or compute.context_tokens is not a whole number of 32 bits")
		}
		f.Compute.ParallelSlots, f.Compute.ContextTokens = slots, context
	}
	if raw := m["artifacts"]; raw != nil {
		list, isList := raw.([]any)
		if !isList {
			return bad("artifacts is not a list")
		}
		for i, x := range list {
			a, why := readArtifact(wire.Obj(x))
			if why != "" {
				return bad("artifact %d: %s", i+1, why)
			}
			f.Artifacts = append(f.Artifacts, a)
		}
	}
	return f
}

// readArtifact reads one artifact; why is "" when it reads. A weights or adapter artifact needs every field the
// kit checks a download against: its sha256 as 64 lowercase hex digits, its size above zero, and its merkle root
// as 64 lowercase hex digits when present (absent on a chain before G8, read as "", which the gate cannot check).
func readArtifact(d wire.Object) (Artifact, string) {
	var a Artifact
	if d == nil {
		return a, "not an object"
	}
	role, ok := enumOf(d["role"], modelregistrytypes.ArtifactRole_value, modelregistrytypes.ArtifactRole_name)
	if !ok {
		return a, fmt.Sprintf("role %v is not one this kit knows", d["role"])
	}
	a.Role = modelregistrytypes.ArtifactRole(role)
	if a.Role == modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_UNSPECIFIED {
		return a, "it has no role"
	}
	a.Path, _ = textOf(d, "path", "path")
	if a.Role == modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_AUX {
		return a, ""
	}
	sha, okSha := textOf(d, "sha256", "sha256")
	root, okRoot := textOf(d, "merkle_root", "merkleRoot")
	size, okSize := uintOf(d, "size_bytes", "sizeBytes", math.MaxUint64)
	switch {
	case !okSha || !lowerHex64.MatchString(sha):
		return a, "the sha256 of a weights file is not 64 lowercase hex digits"
	case !okRoot || (root != "" && !lowerHex64.MatchString(root)):
		return a, "the merkle root of a weights file is not 64 lowercase hex digits"
	case !okSize || size == 0:
		return a, "the size of a weights file is not a whole number above zero"
	}
	a.Sha256, a.SizeBytes, a.MerkleRoot = sha, size, root
	return a, ""
}
