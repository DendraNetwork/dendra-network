package models

import (
	"strings"
	"testing"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The model of an epoch marker is the judge in force, with the sha256 of its weights artifact and the digest of
// its registered compute configuration; a judge whose record does not read, or none in force, is an error.
func TestMarkerJudgeReadsTheJudgeInForce(t *testing.T) {
	f := world()
	f.models = `{"models":[{"id":"text-a","activate_height":"10"},{"id":"nomic-embed-text","activate_height":"10"},
{"id":"judge-1","kind":"MODEL_KIND_JUDGE","activate_height":"10","engines":["ollama-0.34.4"],
"compute":{"engine":"ollama-0.34.4","kv_cache_type":"q8_0","parallel_slots":4,"context_tokens":8192},
"artifacts":[{"path":"t.json","sha256":"` + hexC + `","size_bytes":"5","role":"ARTIFACT_ROLE_AUX"},
{"path":"judge.gguf","sha256":"` + hexA + `","size_bytes":"9","role":"ARTIFACT_ROLE_WEIGHTS","merkle_root":"` + hexB + `"}]}]}`
	id, weights, config, err := MarkerJudge(f)
	want := modelregistrytypes.ComputeConfig{Engine: "ollama-0.34.4", KvCacheType: "q8_0", ParallelSlots: 4, ContextTokens: 8192}.Digest()
	if err != nil || id != "judge-1" || weights != hexA || config != want {
		t.Fatalf("%q %q %q %v", id, weights, config, err)
	}
	f.models = strings.Replace(f.models, `"MODEL_KIND_JUDGE"`, `"MODEL_KIND_JUDGE","min_mem_mb":"x"`, 1)
	if _, _, _, err := MarkerJudge(f); err == nil {
		t.Fatal("an unreadable judge record named")
	}
	f = world()
	f.current = `{"height":"100","work":[{"model":{"id":"text-a"}}],"embedder":{"model":{"id":"nomic-embed-text"}}}`
	if _, _, _, err := MarkerJudge(f); err == nil {
		t.Fatal("no judge in force named one")
	}
}
