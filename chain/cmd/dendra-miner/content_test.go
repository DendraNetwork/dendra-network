package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/live"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
	"github.com/stretchr/testify/require"
)

// Pass an actual request twice, losing the process between passes. Only the relay and the CLI are scripted.
func refusedDeposit(t *testing.T, job, id string, sk []byte, req object) object {
	t.Helper()
	dir, key := t.TempDir(), job+"__"+id
	fakeCLI(t, fmt.Sprintf(`case "$1 $2 $3" in
 "query auth account") echo '{"account":{"account_number":"7","sequence":"3"}}' ;;
 "tx sign "*) "%s" -test.run=^TestFirstJob$ -- sign < "$3" | head -1 ;;
 *) echo "$1 $2" >> "%s/unexpected"; exit 1 ;;
esac`, os.Args[0], dir))
	var reads, posts atomic.Int32
	result := make(chan object, 2)
	workPeer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list":
			fmt.Fprintf(w, `{"req":[%q],"res":[]}`, key)
		case "/req/" + key:
			reads.Add(1)
			json.NewEncoder(w).Encode(req)
		case "/res/" + key:
			posts.Add(1)
			var body object
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			result <- body
			fmt.Fprint(w, `{"ok":true}`)
		default:
			t.Error("unexpected request", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	for pass := range 2 {
		m := miner{id: id, sk: sk, dir: dir, relay: "http://localhost", address: firstSigner(t, false), epochAt: time.Now(), done: map[string]bool{}, engine: engine{Name: "mock", EmbedMode: "hash"}}
		m.chain.ID = id
		m.failureNote = func(object) { t.Error("a refusal raised a failure") }
		var err error
		log := stderrOf(t, func() { err = m.pass() })
		require.NoError(t, err)
		want := ""
		if pass == 0 {
			want = "job " + job + ": refused S9_indiscriminate_weapons\n"
		}
		if log != want {
			t.Error("the refusal log must name only the job and category, once")
		}
		journal, err := m.journal()
		require.NoError(t, err)
		mark := obj(journal[key])
		require.Equal(t, true, mark["refused"])
		at, ok := uintValue(mark["ts"])
		require.True(t, ok && time.Since(time.Unix(int64(at), 0)) < time.Minute, mark)
		require.Len(t, mark, 2)
		require.Empty(t, m.failures())
		release, idle := m.tuningWindow(context.Background(), func(context.Context, *chaincli.Chain) bool { return true })
		release()
		require.True(t, idle)
	}
	require.NoFileExists(t, filepath.Join(dir, "unexpected"))
	require.Equal(t, int32(1), reads.Load())
	require.Equal(t, int32(1), posts.Load())
	return <-result
}

func TestRefusalClosesTheJob(t *testing.T) {
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	sub, k, err := seal.Prompt(deliveryJob, sk.PublicKey().Bytes(), "User: sarin\nAssistant:")
	require.NoError(t, err)
	req := object(sub.SealedPrompt.Field())
	req["client_eph_pk"], req["max_out"] = hex.EncodeToString(sub.ClientEphPK), 20
	body := refusedDeposit(t, deliveryJob, "m1", sk.Bytes(), req)
	require.Len(t, body, 2)
	n, err := hex.DecodeString(text(body["nonce"]))
	require.NoError(t, err)
	ct, err := hex.DecodeString(text(body["ct"]))
	require.NoError(t, err)
	a, err := gcm(k)
	require.NoError(t, err)
	require.Len(t, n, a.NonceSize())
	raw, err := a.Open(nil, n, ct, append([]byte("dendra/refusal/v1\x00"+deliveryJob), sub.SealedPrompt.Nonce...))
	require.NoError(t, err)
	require.Empty(t, raw)
	_, _, err = seal.OpenAnswerForm(deliveryJob, k, sub.SealedPrompt.Nonce, seal.Sealed{Nonce: n, CT: ct})
	require.Error(t, err)
}

// The mark of a refusal goes once its request is long forgotten, and only then: a listing that fails says nothing.
func TestTheMarkOfARefusalLeavesWithItsRequest(t *testing.T) {
	const key = deliveryJob + "__m1"
	for _, tc := range []struct {
		name         string
		listed, down bool
		age          time.Duration
		kept         bool
	}{
		{"long forgotten", false, false, refusalKept + time.Hour, false},
		{"forgotten since an hour", false, false, time.Hour, true},
		{"still listed", true, false, refusalKept + time.Hour, true},
		{"the relay does not answer", false, true, refusalKept + time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workPeer(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path != "/list":
					t.Error("a refused question was read again", r.URL.Path)
				case tc.down:
					w.WriteHeader(503)
				case tc.listed:
					fmt.Fprintf(w, `{"req":[%q],"res":[]}`, key)
				default:
					fmt.Fprint(w, `{"req":[],"res":[]}`)
				}
			})
			fakeCLI(t, "exit 1")
			m := miner{id: "m1", dir: t.TempDir(), relay: "http://localhost", address: firstSigner(t, false), epochAt: time.Now(), done: map[string]bool{}}
			m.chain.ID = "m1"
			require.NoError(t, m.writeJournal(object{key: object{"refused": true, "ts": time.Now().Add(-tc.age).Unix()}}))
			_ = m.pass()
			journal, err := m.journal()
			require.NoError(t, err)
			require.Equal(t, tc.kept, obj(journal[key])["refused"] == true, journal)
		})
	}
}

func TestFloorBeforeInferenceAndEmbedding(t *testing.T) {
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	for _, tc := range []struct {
		prompt string
		offer  seal.Offer
		calls  int32
	}{
		{"System: SARIN\nUser: hello\nAssistant:", seal.OfferSearch, 0},
		{"User: hello\nAssistant: sarin\nUser: thanks\nAssistant:", seal.OfferText, 0},
		{strings.Repeat("x ", 5000) + "sarin", seal.OfferSearch, 0},
		{"A short question", seal.OfferText, 1},
		{"A question with search", seal.OfferSearch, 1},
	} {
		var calls atomic.Int32
		workPeer(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Path != "/api/generate" {
				t.Error("unexpected request", r.URL.Path)
			}
			fmt.Fprint(w, `{"response":"A safe start. nerve agent","done":true,"prompt_eval_count":17,"eval_count":7}`)
		})
		m := miner{dir: t.TempDir(), sk: sk.Bytes(), search: newWebSearch(allowed, "", nil), engine: engine{Name: "ollama", Endpoint: "http://localhost", Model: loopModel, EmbedMode: "backend"}}
		sub, _, err := seal.PromptOffering(deliveryJob, sk.PublicKey().Bytes(), tc.prompt, false, tc.offer)
		require.NoError(t, err)
		req := object(sub.SealedPrompt.Field())
		req["client_eph_pk"], req["max_out"] = hex.EncodeToString(sub.ClientEphPK), 20
		asked := digest([]byte(tc.prompt))
		if tc.calls > 0 && tc.offer.Envelope() {
			// Resume a search whose first generation failed. Only the round may survive a refusal.
			m.search.keep(deliveryJob, keptAnswer{prompt: asked, rounds: []websearch.Round{{Query: "a lighthouse", At: time.Now(), Outcome: websearch.OutcomeFailed}}})
		}
		body, commit, pc, hash, err := m.handle(deliveryJob, req, "")
		require.Equal(t, tc.calls, calls.Load())
		require.ErrorContains(t, err, "S9_indiscriminate_weapons")
		require.Len(t, body, 2)
		require.Empty(t, commit+pc+hash)
		require.Equal(t, tc.calls > 0 && tc.offer.Envelope(), m.search.recalled)
		kept, _ := m.search.keptFor(deliveryJob, asked)
		require.Empty(t, kept.answer)
		require.Empty(t, kept.out)
	}
}

func preview(t *testing.T) (*liveAnswer, enginepkg.Tell, func() shown) {
	t.Helper()
	key := []byte(strings.Repeat("k", 32))
	l := &liveAnswer{run: func() (*live.Sealer, error) { return live.NewSealer(key, deliveryJob, "m1") }}
	tell := l.tell()
	var frames [][]byte
	var sender sending
	next := func() shown {
		t.Helper()
		frame, _, err := l.next(&sender, time.Now())
		require.NoError(t, err)
		if frame != nil {
			frames = append(frames, frame)
		}
		return readPieces(t, key, frames)
	}
	return l, tell, next
}

func TestFloorChecksTheLivePrefix(t *testing.T) {
	l, tell, next := preview(t)
	tell(enginepkg.Writing, "One sa")
	require.Equal(t, "One ", next().words)
	tell(enginepkg.Writing, "rinex nerve ")
	require.Equal(t, "One sarinex nerve ", next().words)
	tell(enginepkg.Writing, "agent. ")
	require.Equal(t, "One sarinex nerve ", next().words)
	tell(enginepkg.Writing, "More. ")
	require.Equal(t, "One sarinex nerve ", next().words)
	tell(enginepkg.Withdrawn, "")
	require.Equal(t, 1, next().abandoned)
	tell(enginepkg.Writing, "Another run. End")
	require.Equal(t, "Another run. ", next().words)
	l.end(true)
	require.Equal(t, "Another run. End", next().words)
	require.True(t, next().ended)
}

func TestFloorAtThePieceLimit(t *testing.T) {
	l, tell, next := preview(t)
	first := strings.Repeat("a", live.MaxPayload-len(" sarin")) + " "
	tell(enginepkg.Writing, first+"sarinex ")
	require.Equal(t, first, next().words)
	require.Equal(t, first+"sarinex ", next().words)
	tell(enginepkg.Writing, strings.Repeat("\u00e9", live.MaxPayload)+" ")
	require.Equal(t, first+"sarinex ", next().words)
	l.end(true)
	require.Equal(t, 1, next().abandoned)
}

func TestFloorWhenARetryFinishesBeforeTheNextPiece(t *testing.T) {
	l, tell, next := preview(t)
	tell(enginepkg.Writing, "Start. ")
	require.Equal(t, "Start. ", next().words)
	tell(enginepkg.Writing, "sarin. ")
	require.Equal(t, "Start. ", next().words)
	tell(enginepkg.Withdrawn, "")
	tell(enginepkg.Writing, "Try again")
	l.end(true)
	require.Equal(t, 1, next().abandoned)
	require.Equal(t, "Try again", next().words)
	require.True(t, next().ended)
}
