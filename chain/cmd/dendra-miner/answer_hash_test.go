package main

// F15 on the kit side: the miner and the juror recompute the public vectors of the answer hash
// (x/jobs/types/testdata/answer_hash_vectors.json), which the chain's own test reads too
// (x/jobs/types/answer_hash_test.go::TestAnswerHashVectors). Three answers to each vector: the specification written
// again in this package (specAnswerHash), the function the miner and the juror call (jobstypes.AnswerHash), and the
// file. The salt of a vector that names a reveal key is the one the miner sends the jurors (reveal.PromptSalt).

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestAnswerHashPublicVectorsOnTheKit(t *testing.T) {
	b, err := os.ReadFile("../../x/jobs/types/testdata/answer_hash_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Domain  string `json:"domain"`
		Vectors []struct {
			Name        string `json:"name"`
			JobID       string `json:"job_id"`
			MinerID     string `json:"miner_id"`
			WeightsHash string `json:"weights_hash"`
			Salt        string `json:"salt"`
			AnswerHex   string `json:"answer_hex"`
			SkHex       string `json:"sk_hex"`
			AnswerHash  string `json:"answer_hash"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	// The file, the specification written here and the code name one domain.
	if doc.Domain != jobstypes.AnswerHashDomain || specAnswerHash("", "", "", "", nil) != jobstypes.AnswerHash("", "", "", "", nil) {
		t.Fatalf("domain %q, the code %q", doc.Domain, jobstypes.AnswerHashDomain)
	}
	// A file that lost its cases would pass the loop below.
	if len(doc.Vectors) < 10 {
		t.Fatalf("%d vectors: the file lost its cases", len(doc.Vectors))
	}
	keyed := 0
	for _, v := range doc.Vectors {
		answer, err := hex.DecodeString(v.AnswerHex)
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if v.SkHex != "" {
			sk, err := hex.DecodeString(v.SkHex)
			if err != nil {
				t.Fatalf("%s: %v", v.Name, err)
			}
			if got := reveal.PromptSalt(sk, v.JobID); got != v.Salt {
				t.Errorf("%s: the reveal key gives the salt %s, the vector says %s", v.Name, got, v.Salt)
			}
			keyed++
		}
		if got := specAnswerHash(v.JobID, v.MinerID, v.WeightsHash, v.Salt, answer); got != v.AnswerHash {
			t.Errorf("%s: the specification gives %s, the vector says %s", v.Name, got, v.AnswerHash)
		}
		if got := jobstypes.AnswerHash(v.JobID, v.MinerID, v.WeightsHash, v.Salt, answer); got != v.AnswerHash {
			t.Errorf("%s: the miner's function gives %s, the vector says %s", v.Name, got, v.AnswerHash)
		}
	}
	if keyed == 0 {
		t.Fatal("no vector names a reveal key: the salt the miner sends is never checked")
	}
}
