package main

// F15 on the honest path: the answer hash the daemon computes is the one it journals and the one its commit sends,
// under the weights the same commit names; and the juror reads the hash and those weights from the chain's query as
// the chain stores them. Each case below fails when one link of that path is cut.

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The daemon's pass computes the answer hash under the weights it reads before the inference
// (miner.commitWeights) and journals it with those weights, so that a replay sends what was computed then.
func TestPassJournalsTheAnswerHashUnderItsWeights(t *testing.T) {
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const id = "dm1f15"
	jid := fmt.Sprintf("job%d", time.Now().UnixMilli())
	key := jid + "__" + id
	k, err := sessionKey(client.Bytes(), sk.PublicKey().Bytes(), jid)
	if err != nil {
		t.Fatal(err)
	}
	a, err := gcm(k)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	ct := a.Seal(nil, nonce, []byte("A question for the pass."), []byte(jid))
	req := object{"client_eph_pk": hex.EncodeToString(client.PublicKey().Bytes()), "nonce": hex.EncodeToString(nonce),
		"ct": hex.EncodeToString(ct), "max_out": json.Number("1")}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/list"):
			_, _ = w.Write([]byte(`{"req":["` + key + `"],"res":[]}`))
		case r.URL.Path == "/req/"+key:
			_, _ = w.Write(raw)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer relay.Close()
	weights := strings.Repeat("4f", 32)
	m := &miner{id: id, relay: relay.URL, dir: t.TempDir(), sk: sk.Bytes(), whash: weights, epochAt: time.Now(),
		engine: engine{Name: "mock", EmbedMode: "hash"}, done: map[string]bool{}}
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	journal, err := m.journal()
	if err != nil {
		t.Fatal(err)
	}
	e := obj(journal[key])
	_, _, _, want, err := m.handle(jid, req, weights)
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, unweighted, err := m.handle(jid, req, "")
	if err != nil {
		t.Fatal(err)
	}
	if want == "" || want == unweighted {
		t.Fatal("the bench measures nothing: the hash does not depend on the weights")
	}
	if text(e["answer_hash"]) != want || text(e["weights_hash"]) != weights {
		t.Fatalf("journal entry %v, want answer_hash %s under weights %s", e, want, weights)
	}
}

// A redo juror re-executes the question whatever the revealed answer: a primary whose commit carries the answer hash
// and the kit's digest of another answer than the one it reveals is re-executed all the same, and so is one whose
// hash this juror's dendrad cannot show, so that the adjudication has the vectors that slash a primary which sealed
// another answer. Only the question decides (TestOpenRedoJurorReexecutesOnlyAProvenPrompt).
func TestOpenRedoJurorReexecutesWhateverTheRevealedAnswer(t *testing.T) {
	other := "An answer the primary never revealed."
	for name, tc := range map[string]struct {
		hash   bool
		unread bool
	}{
		"hash and digest of another answer": {true, false},
		"dendrad without the field":         {false, true},
	} {
		t.Run(name, func(t *testing.T) {
			saved := commitAnswerUnread
			t.Cleanup(func() { commitAnswerUnread = saved })
			commitAnswerUnread = func() bool { return tc.unread }
			f, e := redoWorld(t)
			pc := digest([]byte(redoSalt+"|"+redoPrompt)) + ":" + answerCommitment(redoSalt, other)
			ah := ""
			if tc.hash {
				ah = specAnswerHash("job1", "dm1primary", "", redoSalt, []byte(other))
			}
			f.set("commit-job1__dm1primary", fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q,"model_id":"text-a","answer_hash":%q}}`,
				pc, featureEmbed(other), ah))
			w := f.redoWorker(e, t.TempDir())
			if v, why, _ := judgePrompt("job1", "dm1primary", redoObservation(redoPrompt).reveal, func() (object, error) {
				return w.chain.judgeCommitFields("job1__dm1primary")
			}); v != judgeFalse {
				t.Fatalf("the bench measures nothing: the audit juror opens the answer (%v %s)", v, why)
			}
			w.judge(redoObservation(redoPrompt))
			vec := featureEmbed(redoJurorAnswer)
			if want := "create-commit job1__redo__dm1juror " + vec + " " + vec + " redo"; !strings.Contains(f.read("tx.log"), want) {
				t.Fatalf("the redo juror did not re-execute\n%s", f.read("tx.log"))
			}
		})
	}
}

// The commit replayed from a journal entry sends the answer hash the entry carries.
func TestJournalFlagsSendTheJournaledAnswerHash(t *testing.T) {
	savedAnswer, savedConfig := commitAnswerFlags, commitConfigFlags
	t.Cleanup(func() { commitAnswerFlags, commitConfigFlags = savedAnswer, savedConfig })
	commitConfigFlags = func(string) []string { return nil }
	commitAnswerFlags = func(h string) []string {
		if h == "" {
			return nil
		}
		return []string{"--answer-hash", h}
	}
	h := strings.Repeat("5e", 32)
	got := journalFlags(object{"weights_hash": "w1", "answer_hash": h})
	if want := []string{"--weights-hash", "w1", "--answer-hash", h}; !reflect.DeepEqual(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
}

// The juror reads answer_hash and weights_hash byte for byte from `query jobs get-commit`: the hash was computed on
// those bytes, so a weights_hash that ends in a space is not trimmed, while the two commitments are, as before.
func TestJudgeCommitFieldsReadTheAnswerHashAsStored(t *testing.T) {
	h := strings.Repeat("7c", 32)
	fakeCLI(t, `cat <<'EOF'
{"commit":{"prompt_commit":" pc ","result_commit":" 1,2 ","answer_hash":"`+h+`","weights_hash":"ab "}}
EOF`)
	var c chain
	f, err := c.judgeCommitFields("job1__m1")
	if err != nil {
		t.Fatal(err)
	}
	if text(f["answer_hash"]) != h || text(f["weights_hash"]) != "ab " || text(f["prompt"]) != "pc" || text(f["result"]) != "1,2" {
		t.Fatalf("fields read: %q", f)
	}
}
