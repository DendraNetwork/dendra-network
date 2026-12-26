package main

import (
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// proofBench is a question to a miner whose engine gives one answer, and what the requester keeps of it.
type proofBench struct {
	m          *miner
	jid        string
	key, nonce []byte // of the session, and of the question
	req        object
	salt       string
}

func newProofBench(t *testing.T, answer string) *proofBench {
	t.Helper()
	fixed := func(b string) *ecdh.PrivateKey {
		k, err := ecdh.X25519().NewPrivateKey([]byte(strings.Repeat(b, 32)))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	served, client := fixed("m"), fixed("c")
	b := &proofBench{jid: fmt.Sprintf("job%d", time.Now().UnixMilli())}
	var err error
	if b.key, err = sessionKey(client.Bytes(), served.PublicKey().Bytes(), b.jid); err != nil {
		t.Fatal(err)
	}
	aead, err := gcm(b.key)
	if err != nil {
		t.Fatal(err)
	}
	b.nonce = offerNonceOf(t, b.key, seal.OfferText)
	b.req = object{"client_eph_pk": hex.EncodeToString(client.PublicKey().Bytes()), "nonce": hex.EncodeToString(b.nonce),
		"ct": hex.EncodeToString(aead.Seal(nil, b.nonce, []byte("What is a tide?"), []byte(b.jid))), "max_out": json.Number("200")}
	engineServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(object{"model": "worker", "response": answer, "done": true, "prompt_eval_count": 17, "eval_count": 6, "eval_duration": 3000000000})
	}))
	t.Cleanup(engineServer.Close)
	b.m = &miner{id: "dm1proof", dir: t.TempDir(), sk: served.Bytes(), epochAt: time.Now(), done: map[string]bool{},
		engine: engine{Name: "ollama", Endpoint: engineServer.URL, Model: "worker", EmbedMode: "hash", NumCtx: 8192}}
	b.salt = reveal.PromptSalt(served.Bytes(), b.jid)
	return b
}

// read is a requester of today: it opens the answer, then the proof, from the bytes of the deposit.
func (b *proofBench) read(t *testing.T, deposit []byte) (answer, salt string) {
	t.Helper()
	var doc struct {
		Nonce, CT string
		Proof     seal.ProofField
	}
	if err := json.Unmarshal(deposit, &doc); err != nil {
		t.Fatal(err)
	}
	nonce, _ := hex.DecodeString(doc.Nonce)
	ct, _ := hex.DecodeString(doc.CT)
	answer, err := seal.OpenAnswer(b.jid, b.key, b.nonce, seal.Sealed{Nonce: nonce, CT: ct})
	if err != nil {
		t.Fatal(err)
	}
	if salt, err = doc.Proof.Open(b.jid, b.key, b.nonce); err != nil {
		t.Fatal(err)
	}
	return answer, salt
}

// With the proof of a result, its requester finds the hash that the miner commits, and nobody else finds the salt.
func TestTheRequesterRecomputesTheHashOfTheAnswer(t *testing.T) {
	for _, answer := range []string{"The sea that rises and falls.", "4", "\u00c9t\u00e9 \u00e0 No\u00ebl", "\u05e9\u05dc\u05d5\u05dd \u0645\u0631\u062d\u0628\u0627", "\U0001F30A\U0001F469\u200d\U0001F680"} {
		for _, weights := range []string{"", strings.Repeat("4f", 32)} {
			b := newProofBench(t, answer)
			body, _, _, hash, err := b.m.handle(b.jid, b.req, weights)
			if err != nil {
				t.Fatal(err)
			}
			deposit, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			got, salt := b.read(t, deposit)
			if got != answer || salt != b.salt {
				t.Fatalf("the requester reads %q with the salt %q", got, salt)
			}
			if again := specAnswerHash(b.jid, "dm1proof", weights, salt, []byte(got)); again != hash {
				t.Errorf("%q under %q: the requester finds %s, the miner commits %s", answer, weights, again, hash)
			}
			if strings.Contains(string(deposit), b.salt) {
				t.Errorf("the deposit tells the salt: %s", deposit)
			}
		}
	}
}

// A deposit that leaves no room for a proof goes without one, as before the proof existed.
func TestAnAnswerWithoutRoomForAProof(t *testing.T) {
	const relayBound = 1 << 20 // cmd/dendra-relay/config.go::maxBody
	b := newProofBench(t, "")
	for _, c := range []struct {
		ct    int
		proof bool
	}{{8192 * 2 * 16, true}, {relayBound - 1024, true}, {relayBound - 1022, false}, {relayBound - 128, false}} {
		body := object{"nonce": strings.Repeat("0", 24), "ct": strings.Repeat("0", c.ct), "in_tok": 131072, "out_tok": 8192, "web_search": true, "kit_version": 4294967295}
		addProof(body, b.jid, b.key, b.nonce, b.salt)
		deposit, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		if (body["proof"] != nil) != c.proof || len(deposit) > relayBound {
			t.Errorf("an answer of %d figures: proof %v, a deposit of %d bytes", c.ct, body["proof"] != nil, len(deposit))
		}
	}
	body := object{"ct": "00"}
	if addProof(body, b.jid, b.key[:3], b.nonce, b.salt); body["proof"] != nil || len(body) != 1 {
		t.Errorf("a proof that cannot be made leaves %v", body)
	}
}

// A whole pass leaves the salt nowhere: not in the files of the kit, not in what it prints, not in the commands it runs. The
// deposit cannot be signed here, so the answer waits in the journal, and its proof with it, sealed as it will leave.
func TestAPassTellsTheSaltToNobody(t *testing.T) {
	b := newProofBench(t, "")
	b.m.engine = engine{Name: "mock", EmbedMode: "hash"} // it is always loaded
	commands := filepath.Join(t.TempDir(), "commands")
	fakeCLI(t, `echo "$@" >> '`+commands+`'; exit 1`)
	raw, err := json.Marshal(b.req)
	if err != nil {
		t.Fatal(err)
	}
	key := b.jid + "__" + b.m.id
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
	b.m.relay = relay.URL
	said := ""
	said += captureMinerStdout(t, func([]string) int {
		said += stderrOf(t, func() {
			if err := b.m.pass(); err != nil {
				t.Error(err)
			}
		})
		return 0
	}, nil)
	journal, err := b.m.journal()
	if err != nil {
		t.Fatal(err)
	}
	entry := obj(journal[key])
	deposit, err := json.Marshal(obj(entry["sealed"]))
	if err != nil {
		t.Fatal(err)
	}
	if answer, salt := b.read(t, deposit); salt != b.salt || specAnswerHash(b.jid, b.m.id, "", salt, []byte(answer)) != text(entry["answer_hash"]) {
		t.Fatalf("the answer that waits gives %q, %q, which is not the hash of %v", answer, salt, entry)
	}
	files := 0
	if err := filepath.WalkDir(b.m.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if files++; strings.Contains(string(body), b.salt) {
			t.Errorf("%s holds the salt: %s", path, body)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ran, err := os.ReadFile(commands)
	if err != nil || files == 0 || len(ran) == 0 {
		t.Fatalf("the bench measures nothing: %d files, commands %q, %v", files, ran, err)
	}
	if strings.Contains(said, b.salt) || strings.Contains(string(ran), b.salt) {
		t.Errorf("the salt is told: %s\n%s", said, ran)
	}
}
