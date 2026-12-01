package types_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// embeddingHashVector is one case of testdata/embedding_hash_vectors.json, the public vectors of the embedding hash,
// computed by an independent implementation over hashlib.
type embeddingHashVector struct {
	Name          string `json:"name"`
	JobID         string `json:"job_id"`
	MinerID       string `json:"miner_id"`
	WeightsHash   string `json:"weights_hash"`
	Salt          string `json:"salt"`
	Embedding     string `json:"embedding"`
	SkHex         string `json:"sk_hex"`
	EmbeddingHash string `json:"embedding_hash"`
}

func readEmbeddingHashVectors(t *testing.T) []embeddingHashVector {
	t.Helper()
	b, err := os.ReadFile("testdata/embedding_hash_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Domain  string                `json:"domain"`
		Vectors []embeddingHashVector `json:"vectors"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Domain != types.EmbeddingHashDomain {
		t.Fatalf("the vectors name the domain %q, the code %q", doc.Domain, types.EmbeddingHashDomain)
	}
	// A file that lost its cases would pass every loop below.
	if len(doc.Vectors) < 10 {
		t.Fatalf("%d vectors: the file lost its cases", len(doc.Vectors))
	}
	return doc.Vectors
}

func TestEmbeddingHashVectors(t *testing.T) {
	seen := map[string]string{}
	for _, v := range readEmbeddingHashVectors(t) {
		if v.SkHex != "" {
			sk, err := hex.DecodeString(v.SkHex)
			if err != nil {
				t.Fatalf("%s: %v", v.Name, err)
			}
			salt := sha256.Sum256(append(append(sk, "dendra-prompt-commit-v1"...), v.JobID...))
			if hex.EncodeToString(salt[:]) != v.Salt {
				t.Errorf("%s: the salt is not the prompt salt of its key", v.Name)
			}
		}
		got := types.EmbeddingHash(v.JobID, v.MinerID, v.WeightsHash, v.Salt, v.Embedding)
		if got != v.EmbeddingHash {
			t.Errorf("%s: %s, the vector says %s", v.Name, got, v.EmbeddingHash)
		}
		if !types.IsAnswerHash(got) {
			t.Errorf("%s: %q is not in the form the chain accepts on a primary commit", v.Name, got)
		}
		if err := types.ValidateCommitResult(types.CommitKeyPrimary, got); err != nil {
			t.Errorf("%s: the chain refuses its own embedding hash: %v", v.Name, err)
		}
		if other, dup := seen[got]; dup {
			t.Errorf("%s and %s hash the same", v.Name, other)
		}
		seen[got] = v.Name
		// The domain keeps the embedding hash apart from the answer hash of the same parts.
		if types.AnswerHash(v.JobID, v.MinerID, v.WeightsHash, v.Salt, []byte(v.Embedding)) == got {
			t.Errorf("%s: the embedding hash is the answer hash of the same parts", v.Name)
		}
	}
}

// with-weights and cut-ambiguity give one byte stream when their parts are joined without lengths.
func TestEmbeddingHashCutsApartTheUnprefixedStream(t *testing.T) {
	byName := map[string]embeddingHashVector{}
	for _, v := range readEmbeddingHashVectors(t) {
		byName[v.Name] = v
	}
	a, aok := byName["with-weights"]
	b, bok := byName["cut-ambiguity"]
	if !aok || !bok {
		t.Fatal("pair missing")
	}
	flat := func(v embeddingHashVector) string {
		return v.JobID + v.MinerID + v.WeightsHash + v.Salt + v.Embedding
	}
	if flat(a) != flat(b) {
		t.Fatal("the pair no longer shares its unprefixed stream, it tests nothing")
	}
	if a.EmbeddingHash == b.EmbeddingHash {
		t.Fatal("one hash for two cuts of one stream")
	}
}

func TestValidateCommitResult(t *testing.T) {
	hash := strings.Repeat("0123456789abcdef", 4)
	accepted := []struct {
		kind   types.CommitKeyKind
		result string
	}{
		{types.CommitKeyPrimary, hash},
		{types.CommitKeyRedoVerdict, types.RedoVerdictInvalid},
		{types.CommitKeyRedoVerdict, types.RedoVerdictValid},
		// The audit verdict, the epoch marker and a key of no genre keep the length bound of CreateCommit only.
		{types.CommitKeyVerdict, "0"},
		{types.CommitKeyVerdict, "anything"},
		{types.CommitKeyEpochMarker, "some marker"},
		{types.CommitKeyInvalid, "12,-3,7"},
	}
	for _, c := range accepted {
		if err := types.ValidateCommitResult(c.kind, c.result); err != nil {
			t.Errorf("kind %v, %q refused: %v", c.kind, c.result, err)
		}
	}
	refused := []struct {
		kind   types.CommitKeyKind
		result string
		why    string
	}{
		{types.CommitKeyPrimary, "12,-3,7", "embedding hash"},
		{types.CommitKeyPrimary, "", "embedding hash"},
		{types.CommitKeyPrimary, strings.ToUpper(hash), "embedding hash"},
		{types.CommitKeyPrimary, hash[:63], "embedding hash"},
		{types.CommitKeyPrimary, hash + "0", "embedding hash"},
		{types.CommitKeyRedo, hash, "retired"},
		{types.CommitKeyRedo, "12,-3,7", "retired"},
		{types.CommitKeyRedo, "", "retired"},
		{types.CommitKeyRedoVerdict, "", "redo verdict"},
		{types.CommitKeyRedoVerdict, "2", "redo verdict"},
		{types.CommitKeyRedoVerdict, "01", "redo verdict"},
		{types.CommitKeyRedoVerdict, " 1", "redo verdict"},
		{types.CommitKeyRedoVerdict, hash, "redo verdict"},
	}
	for _, c := range refused {
		err := types.ValidateCommitResult(c.kind, c.result)
		if err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("kind %v, %q: %v, want an error naming %q", c.kind, c.result, err, c.why)
		}
	}
}

func TestValidateGenesisCommitResultReadsTheGenreOfTheKey(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	ok := []types.Commit{
		{JobId: "jobG__dm1alice", ResultCommit: hash},
		{JobId: "jobG__redo__verdict__dm1bob", ResultCommit: types.RedoVerdictValid},
		{JobId: "jobG__verdict__dm1carol", ResultCommit: "0"},
		{JobId: "e3__reveals__dm1dave", ResultCommit: "marker"},
		// A key of no genre ParseCommitKey serves is not a primary.
		{JobId: "0", ResultCommit: "12,-3,7"},
	}
	for _, c := range ok {
		if err := types.ValidateGenesisCommitResult(c); err != nil {
			t.Errorf("%q refused: %v", c.JobId, err)
		}
	}
	bad := []types.Commit{
		// The kind label is the sender's: the key decides.
		{JobId: "jobG__dm1alice", Kind: "verdict", ResultCommit: "12,-3,7"},
		{JobId: "jobG__redo__dm1bob", ResultCommit: hash},
		{JobId: "jobG__redo__verdict__dm1bob", ResultCommit: "yes"},
	}
	for _, c := range bad {
		err := types.ValidateGenesisCommitResult(c)
		if err == nil || !strings.Contains(err.Error(), c.JobId) {
			t.Errorf("%q: %v, want an error naming the key", c.JobId, err)
		}
	}
}
