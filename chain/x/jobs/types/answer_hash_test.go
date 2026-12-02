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

// answerHashVector is one case of testdata/answer_hash_vectors.json, the public vectors the miner's test
// (cmd/dendra-miner/answer_hash_test.go) and an independent Python implementation
// (services/tests/test_answer_hash_vectors.py) recompute too.
type answerHashVector struct {
	Name        string `json:"name"`
	JobID       string `json:"job_id"`
	MinerID     string `json:"miner_id"`
	WeightsHash string `json:"weights_hash"`
	Salt        string `json:"salt"`
	AnswerHex   string `json:"answer_hex"`
	SkHex       string `json:"sk_hex"`
	AnswerHash  string `json:"answer_hash"`
}

func readAnswerHashVectors(t *testing.T) []answerHashVector {
	t.Helper()
	b, err := os.ReadFile("testdata/answer_hash_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Domain  string             `json:"domain"`
		Vectors []answerHashVector `json:"vectors"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Domain != types.AnswerHashDomain {
		t.Fatalf("the vectors name the domain %q, the code %q", doc.Domain, types.AnswerHashDomain)
	}
	// A file that lost its cases would pass every loop below.
	if len(doc.Vectors) < 10 {
		t.Fatalf("%d vectors: the file lost its cases", len(doc.Vectors))
	}
	return doc.Vectors
}

func TestAnswerHashVectors(t *testing.T) {
	seen := map[string]string{}
	for _, v := range readAnswerHashVectors(t) {
		answer, err := hex.DecodeString(v.AnswerHex)
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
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
		got := types.AnswerHash(v.JobID, v.MinerID, v.WeightsHash, v.Salt, answer)
		if got != v.AnswerHash {
			t.Errorf("%s: %s, the vector says %s", v.Name, got, v.AnswerHash)
		}
		if !types.IsAnswerHash(got) {
			t.Errorf("%s: %q is not in the form the chain accepts", v.Name, got)
		}
		if other, dup := seen[got]; dup {
			t.Errorf("%s and %s hash the same", v.Name, other)
		}
		seen[got] = v.Name
	}
}

// The boundary pairs give one byte stream when their parts are joined without lengths: each pair must hash apart,
// which only the length prefixes do.
func TestAnswerHashBoundaryPairsShareTheUnprefixedStream(t *testing.T) {
	byName := map[string]answerHashVector{}
	for _, v := range readAnswerHashVectors(t) {
		byName[v.Name] = v
	}
	flat := func(v answerHashVector) string {
		a, _ := hex.DecodeString(v.AnswerHex)
		return v.JobID + v.MinerID + v.WeightsHash + v.Salt + string(a)
	}
	for _, pair := range [][2]string{
		{"boundary-miner-weights-a", "boundary-miner-weights-b"},
		{"boundary-salt-answer-a", "boundary-salt-answer-b"},
		{"boundary-job-miner-a", "boundary-job-miner-b"},
	} {
		a, aok := byName[pair[0]]
		b, bok := byName[pair[1]]
		if !aok || !bok {
			t.Fatalf("pair %v missing", pair)
		}
		if flat(a) != flat(b) {
			t.Errorf("%v: the pair no longer shares its unprefixed stream, it tests nothing", pair)
		}
		if a.AnswerHash == b.AnswerHash {
			t.Errorf("%v: one hash for two cuts of one stream", pair)
		}
	}
}

func TestIsAnswerHash(t *testing.T) {
	ok := strings.Repeat("0123456789abcdef", 4)
	if !types.IsAnswerHash(ok) {
		t.Fatal("a lowercase hex digest of 64 digits refused")
	}
	for label, s := range map[string]string{
		"empty":      "",
		"63 digits":  ok[:63],
		"65 digits":  ok + "0",
		"upper case": strings.ToUpper(ok),
		"one upper":  ok[:63] + "F",
		"not hex":    ok[:63] + "g",
		"space":      ok[:63] + " ",
		"leading 0x": "0x" + ok[:62],
		"non ascii":  ok[:62] + string([]byte{0xc3, 0xa9}), // two bytes of one non-ASCII letter: 64 bytes in all
		"128 digits": ok + ok,
		"nul":        ok[:63] + "\x00",
		"odd length": strings.Repeat("ab", 31) + "a",
	} {
		if types.IsAnswerHash(s) {
			t.Errorf("%s: %q accepted", label, s)
		}
	}
}
