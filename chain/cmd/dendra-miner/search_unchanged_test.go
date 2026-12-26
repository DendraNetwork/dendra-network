package main

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// unchangedDigest is the digest of unchangedTranscript as the miner wrote it before it could search. It was computed by this
// same file on that code. It changes only when a question without an offer of search is served in another way.
const unchangedDigest = "de5cb07be958fbff518aee4ff2ba3252fc7e16956ec16192a8ff498737b930c4"

// A question that does not offer to read an envelope is served as before the web search existed: the same requests to the
// engine, byte for byte, the same answer, the same commitments and the same pieces.
func TestAQuestionWithoutAnOfferIsServedAsBefore(t *testing.T) {
	transcript := unchangedTranscript(t, nil)
	if path := os.Getenv("DENDRA_TEST_TRANSCRIPT"); path != "" {
		if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(transcript, "engine POST /api/generate") {
		t.Fatal("the bench measures nothing: the engine was not asked")
	}
	if got := digest([]byte(withoutProof(t, transcript))); got != unchangedDigest {
		t.Errorf("digest %s, want %s. The transcript:\n%s", got, unchangedDigest, transcript)
	}
}

// withoutProof takes the field of the proof (answer_proof_test.go) off a transcript, where every answer has it.
func withoutProof(t *testing.T, transcript string) string {
	t.Helper()
	if strings.Count(transcript, " out_tok proof") != strings.Count(transcript, "== ") {
		t.Errorf("the proof is not on every answer:\n%s", transcript)
	}
	return strings.ReplaceAll(transcript, " out_tok proof", " out_tok")
}

// A miner that can search says so beside every answer, and changes nothing else of a question that offers none.
func TestAQuestionWithoutAnOfferOnAMinerThatCanSearch(t *testing.T) {
	s := newWebSearch(allowed, "nowhere", nil)
	s.sign(true)
	transcript := unchangedTranscript(t, s)
	before := strings.ReplaceAll(withoutProof(t, transcript), " web_search]", "]")
	if strings.Count(transcript, " web_search]") != strings.Count(transcript, "== ") {
		t.Errorf("the word of the deposit is not on every answer:\n%s", transcript)
	}
	if got := digest([]byte(before)); got != unchangedDigest {
		t.Errorf("digest %s, want %s. The transcript:\n%s", got, unchangedDigest, transcript)
	}
}

// unchangedTranscript plays the questions on a miner that has this search.
func unchangedTranscript(t *testing.T, search *webSearch) string {
	t.Setenv(hwsend.SpeedFileEnv, t.TempDir()+"/speed.json")
	fakeCLI(t, "exit 1")
	fixed := func(b byte) *ecdh.PrivateKey {
		k, err := ecdh.X25519().NewPrivateKey([]byte(strings.Repeat(string(b), 32)))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	served, client := fixed('m'), fixed('c')
	var out strings.Builder
	for _, c := range []struct {
		name     string
		offer    seal.Offer
		live     bool
		refuses  bool // the engine refuses to reason
		limit    int
		context  int
		question string
		answer   string
	}{
		{"offers text", seal.OfferText, false, false, 200, 8192, "User: What is a tide?\nAssistant:", "The sea that rises and falls."},
		{"offers nothing", seal.OfferNone, false, false, 0, 0, "What is a tide?", "The sea that rises and falls."},
		{"live words", seal.OfferText, true, false, 200, 8192, "User: What is a tide?\nAssistant:", "The sea that rises and falls."},
		{"no reasoning", seal.OfferText, false, true, 200, 8192, "User: Search the web for tides.\nAssistant:", "I cannot search."},
		{"no reasoning, live words", seal.OfferText, true, true, 200, 8192, "User: Search the web for tides.\nAssistant:", "I cannot search."},
		{"an answer that begins like an envelope", seal.OfferText, false, false, 200, 8192, "User: Write it.\nAssistant:", "dendra/answer/v2\n{}"},
	} {
		fmt.Fprintf(&out, "== %s\n", c.name)
		jid := "w-" + strings.ReplaceAll(c.name, " ", "-")
		var mu sync.Mutex
		relay := newHeldRelay(t, false)
		engineServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			fmt.Fprintf(&out, "engine %s %s %s %s\n", r.Method, r.URL.Path, r.Header.Get("Content-Type"), body)
			mu.Unlock()
			var asked struct{ Think, Stream bool }
			_ = json.Unmarshal(body, &asked)
			if asked.Think && c.refuses {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if asked.Think {
				writeWords(w, "thinking", "Hmm.")
			}
			half := len(c.answer) / 2
			if asked.Stream {
				writeWords(w, "response", c.answer[:half], c.answer[half:])
				endWords(w)
				return
			}
			_ = json.NewEncoder(w).Encode(object{"model": "worker", "response": c.answer, "done": true, "prompt_eval_count": 17, "eval_count": 6, "eval_duration": 3000000000})
		}))
		key, err := sessionKey(client.Bytes(), served.PublicKey().Bytes(), jid)
		if err != nil {
			t.Fatal(err)
		}
		sealer, _ := gcm(key)
		nonce := make([]byte, 12) // no offer
		if c.offer == seal.OfferText {
			nonce = offerNonceOf(t, key, c.offer)
		}
		req := object{"client_eph_pk": hex.EncodeToString(client.PublicKey().Bytes()), "nonce": hex.EncodeToString(nonce),
			"ct": hex.EncodeToString(sealer.Seal(nil, nonce, []byte(c.question), []byte(jid))), "max_out": c.limit}
		if c.live {
			req[live.BodyField], _ = live.TokenHash(live.Token(key, jid, "m1"))
		}
		m := &miner{id: "m1", relay: relay.URL, dir: t.TempDir(), sk: served.Bytes(), epochAt: time.Now(), done: map[string]bool{}, search: search,
			engine: engine{Name: "ollama", Endpoint: engineServer.URL, Model: "worker", EmbedMode: "hash", NumCtx: c.context}}
		body, commit, pcommit, hash, err := m.handle(jid, req, "weights")
		if err != nil {
			t.Fatal(err)
		}
		answerNonce, _ := hex.DecodeString(text(body["nonce"]))
		ct, _ := hex.DecodeString(text(body["ct"]))
		plain, err := sealer.Open(nil, answerNonce, ct, []byte(jid))
		if err != nil {
			t.Fatalf("the answer is not sealed as before: %v", err)
		}
		fmt.Fprintf(&out, "answer %q\nfields %v in %v out %v\nresult %s\nprompt %s\nhash %s\n", plain, slices.Sorted(maps.Keys(body)),
			body["in_tok"], body["out_tok"], commit, pcommit, hash)
		if c.live {
			opener, err := live.NewOpener(key, jid, "m1")
			if err != nil {
				t.Fatal(err)
			}
			// The status goes first unless the words are ready before it, so it counts as sent whatever the machine's speed.
			words, kinds, ended := "", map[byte]bool{live.KindStatus: true}, false
			waitFor(t, 15*time.Second, func() bool {
				var frames [][]byte
				relay.read(func() { frames, relay.frames = relay.frames, nil })
				for _, frame := range frames {
					p, err := opener.Open(frame)
					if err != nil {
						t.Fatal(err)
					}
					kinds[p.Kind] = true
					if p.Kind == live.KindText {
						words += string(p.Payload)
					}
					ended = ended || p.Kind == live.KindEnd
				}
				return ended
			})
			fmt.Fprintf(&out, "live %q kinds %v\n", words, slices.Sorted(maps.Keys(kinds)))
		}
		engineServer.Close()
	}
	return out.String()
}

// offerNonceOf writes the nonce of an offer of text, which package seal gives only with a sealed question.
func offerNonceOf(t *testing.T, key []byte, offer seal.Offer) []byte {
	t.Helper()
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("dendra/accept-answer/v1"))
	nonce := mac.Sum(nil)[:12]
	if seal.OfferOf(key, nonce) != offer {
		t.Fatal("the bench writes another offer")
	}
	return nonce
}
