package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const deliveryJob = "w123"
const deliveryKey = deliveryJob + "__m1"

func deliveryMiner(t *testing.T, handler http.HandlerFunc) *miner {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	fakeCLI(t, "exit 1")
	return &miner{id: "m1", relay: srv.URL, dir: t.TempDir(), epochAt: time.Now(), done: map[string]bool{}, engine: engine{Name: "mock", EmbedMode: "hash"}}
}

func deliveryList(w http.ResponseWriter) { fmt.Fprintf(w, `{"req":[%q],"res":[]}`, deliveryKey) }

func TestDeliveryListingRetry(t *testing.T) {
	for _, reason := range []string{"transport", "HTTP 429", "missing request queue"} {
		t.Run(reason, func(t *testing.T) {
			var recover atomic.Bool
			var full, reads atomic.Int32
			m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/list" {
					reads.Add(1)
					w.WriteHeader(404)
					return
				}
				if r.URL.Query().Get("suffix") != "__m1" {
					full.Add(1)
				}
				if recover.Load() {
					deliveryList(w)
					return
				}
				switch reason {
				case "transport":
					panic(http.ErrAbortHandler)
				case "HTTP 429":
					w.WriteHeader(429)
				default:
					fmt.Fprint(w, `{"res":[]}`)
				}
			})
			if err := m.pass(); err == nil || !strings.Contains(err.Error(), reason) {
				t.Fatalf("unread queue reported as %v; want %s", err, reason)
			}
			if reads.Load() != 0 || full.Load() != 0 {
				t.Fatalf("unread queue caused reads=%d global listings=%d", reads.Load(), full.Load())
			}
			recover.Store(true)
			if err := m.pass(); err != nil || reads.Load() != 1 {
				t.Fatalf("next poll reads=%d, error %v", reads.Load(), err)
			}
		})
	}
}

func TestDeliveryMissingEnvelope(t *testing.T) {
	var visible atomic.Bool
	var reads atomic.Int32
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list" {
			if visible.Load() {
				deliveryList(w)
			} else {
				fmt.Fprint(w, `{"req":[],"res":[]}`)
			}
			return
		}
		reads.Add(1)
		w.WriteHeader(404)
	})
	if err := m.pass(); err != nil || reads.Load() != 0 || len(m.done) != 0 {
		t.Fatalf("unseen request claimed: reads=%d done=%v err=%v", reads.Load(), m.done, err)
	}
	visible.Store(true)
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	checkDeliveryFailure(t, m, "fetch", "HTTP 404")
}

func checkDeliveryFailure(t *testing.T, m *miner, kind, reason string) {
	t.Helper()
	e := obj(m.failures()[deliveryKey])
	l, _ := e["last_at"].(json.Number)
	last, _ := l.Float64()
	v, _ := e["next_at"].(json.Number)
	next, _ := v.Float64()
	n, _ := pythonInt(e["failures"])
	if text(e["kind"]) != kind || !strings.Contains(text(e["why"]), reason) || n < 1 || last <= 0 || next <= last || e["abandoned"] == true || m.done[deliveryKey] {
		t.Fatalf("missing retry for %s (%s): stage=%v reason=%v attempts=%d", kind, reason, e["kind"], e["why"], n)
	}
}

func sealedDelivery(t *testing.T) ([]byte, object) {
	t.Helper()
	sk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := sessionKey(pk.Bytes(), sk.PublicKey().Bytes(), deliveryJob)
	if err != nil {
		t.Fatal(err)
	}
	a, err := gcm(key)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, a.NonceSize())
	ct := a.Seal(nil, nonce, []byte("Private test question"), []byte(deliveryJob))
	return sk.Bytes(), object{"client_eph_pk": hex.EncodeToString(pk.PublicKey().Bytes()), "nonce": hex.EncodeToString(nonce), "ct": hex.EncodeToString(ct), "max_out": 20}
}

func TestDeliveryStops(t *testing.T) {
	for _, tc := range []struct {
		name, stage, reason string
		fetched             bool
	}{
		{"read", "fetch", "HTTP 503", true}, {"unreadable", "fetch", "JSON", true}, {"envelope", "decrypt", "envelope", true},
		{"drain", "serve", "draining", false}, {"weights", "serve", "weights", false}, {"engine", "serve", "engine", false}, {"unloaded", "serve", "loaded", false},
		{"generation", "generation", "generation", true}, {"embedding", "embedding", "embedding", true}, {"deposit", "deposit", "response", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sk, envelope := sealedDelivery(t)
			var fetched atomic.Int32
			var reasoned atomic.Bool
			m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/list":
					deliveryList(w)
				case "/req/" + deliveryKey:
					fetched.Add(1)
					switch tc.name {
					case "read":
						w.WriteHeader(503)
					case "unreadable":
						fmt.Fprint(w, "[")
					case "envelope":
						bad := object{}
						for k, v := range envelope {
							bad[k] = v
						}
						bad["ct"] = "00"
						json.NewEncoder(w).Encode(bad)
					default:
						json.NewEncoder(w).Encode(envelope)
					}
				case "/api/ps":
					if tc.name == "engine" {
						panic(http.ErrAbortHandler)
					}
					if tc.name == "unloaded" {
						fmt.Fprint(w, `{"models":[{"name":"other"}]}`)
					} else {
						fmt.Fprint(w, `{"models":[{"name":"worker:latest"}]}`)
					}
				case "/api/generate":
					if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"think":true`) {
						reasoned.Store(true)
					}
					if tc.name == "generation" {
						w.WriteHeader(503)
					} else {
						fmt.Fprint(w, `{"response":"Private test answer"}`)
					}
				default:
					w.WriteHeader(503)
				}
			})
			m.sk = sk
			switch tc.name {
			case "engine", "unloaded", "generation", "embedding":
				m.engine = engine{Name: "ollama", Endpoint: m.relay, Model: "worker", EmbedMode: "hash"}
				if tc.name == "embedding" {
					m.engine.EmbedMode = "backend"
					m.engine.EmbedModel = "embed"
				}
			case "drain":
				if err := os.WriteFile(filepath.Join(m.dir, "drain"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			case "weights":
				m.serving.gate = &fixedGate{v: refused("its weights differ")}
				m.model = "worker"
			}
			if err := m.pass(); err != nil {
				t.Fatal(err)
			}
			checkDeliveryFailure(t, m, tc.stage, tc.reason)
			if (fetched.Load() > 0) != tc.fetched {
				t.Fatalf("fetches=%d", fetched.Load())
			}
			if generates := tc.name == "generation" || tc.name == "embedding"; reasoned.Load() != generates {
				t.Fatalf("the job was asked with reasoning: %v", reasoned.Load())
			}
			j, err := m.journal()
			if err != nil {
				t.Fatal(err)
			}
			if tc.stage == "deposit" {
				if len(obj(obj(j[deliveryKey])["sealed"])) == 0 {
					t.Fatal("sealed response missing from durable journal before deposit")
				}
			} else if len(j) != 0 {
				t.Fatal("refused work entered the commitment journal")
			}
		})
	}
}

func TestDeliveryReplaysUnlistedCommit(t *testing.T) {
	var served atomic.Int32
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list" {
			fmt.Fprint(w, `{"req":[],"res":[]}`)
			return
		}
		served.Add(1)
		w.WriteHeader(500)
	})
	const hash = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	if err := m.writeJournal(object{deliveryKey: object{"commit": hash, "deposited": true}}); err != nil {
		t.Fatal(err)
	}
	m.chain.ChainID = "dendra-testnet"
	log := filepath.Join(t.TempDir(), "attempts")

	fakeCLI(t, `case "$*" in *"tx jobs create-commit"*) echo attempt >> "`+log+`"; echo '{"code":5,"txhash":"`+hash+`"}';; *) exit 1;; esac`)
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	checkDeliveryFailure(t, m, "anchor", "refused")
	if data, _ := os.ReadFile(log); string(data) != "attempt\n" {
		t.Fatalf("commit attempts=%q", data)
	}
	// Reopen the same directory with no in-memory state during backoff.
	m = &miner{id: m.id, dir: m.dir, relay: m.relay, chain: m.chain, epochAt: time.Now(), done: map[string]bool{}}
	fakeCLI(t, `case "$*" in *"query jobs get-commit"*) echo '{"commit":{"result_commit":"`+hash+`"}}';; *"tx jobs create-commit"*) echo duplicate >> "`+log+`";; *) exit 1;; esac`)
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	j, err := m.journal()
	if err != nil || len(j) != 0 || !m.done[deliveryKey] || served.Load() != 0 {
		t.Fatalf("unlisted commit still pending, done=%v reads=%d err=%v", m.done, served.Load(), err)
	}
	if data, _ := os.ReadFile(log); string(data) != "attempt\n" {
		t.Fatalf("duplicate commit: %q", data)
	}
}

func TestDeliveryLoadsTheWorkModelBeforeFetch(t *testing.T) {
	var loaded, fetched atomic.Bool
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list":
			deliveryList(w)
		case "/api/ps":
			if loaded.Load() {
				fmt.Fprint(w, `{"models":[{"model":"worker:latest"}]}`)
			} else {
				fmt.Fprint(w, `{"models":[]}`)
			}
		case "/api/generate":
			var body struct {
				Model, Prompt string
				Options       struct {
					Context int `json:"num_ctx"`
				}
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "worker" || body.Prompt != "" || body.Options.Context != 8192 {
				t.Errorf("unexpected model load: %+v, %v", body, err)
				w.WriteHeader(400)
				return
			}
			loaded.Store(true)
			fmt.Fprint(w, `{"done":true,"done_reason":"load"}`)
		case "/req/" + deliveryKey:
			fetched.Store(loaded.Load())
			w.WriteHeader(404)
		default:
			w.WriteHeader(404)
		}
	})
	m.engine = engine{Name: "ollama", Endpoint: m.relay, Model: "worker", EmbedMode: "hash"}
	m.model = "worker"
	m.serving.gate = &fixedGate{v: served(8192)}
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	if !fetched.Load() {
		t.Fatal("cold model was never loaded before the request")
	}
}

func TestDeliveryCommitDiagnostics(t *testing.T) {
	for _, tc := range []struct{ name, commit, chainID, want string }{
		{"incompatible", "1,0", "", "compatible commitment"},
		{"before_broadcast", strings.Repeat("ab", 32), "", "not broadcast"},
		{"inclusion_unknown", strings.Repeat("ab", 32), "dendra-testnet", "inclusion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"req":[],"res":[%q]}`, deliveryKey) })
			baseFlags, baseRead := commitAnswerFlags, commitAnswerReadBelow
			t.Cleanup(func() { commitAnswerFlags = baseFlags; commitAnswerReadBelow = baseRead })
			commitAnswerFlags = func(string) []string { return nil }
			commitAnswerReadBelow = func() bool { return false }
			m.chain.ChainID = tc.chainID
			if tc.name == "inclusion_unknown" {
				// A cached transaction has no fresh inclusion receipt. The replay will check the commitment again.
				fakeCLI(t, `case "$*" in *"tx jobs create-commit"*) echo '{"code":19,"codespace":"sdk","txhash":"`+strings.Repeat("ab", 32)+`"}';; *) exit 1;; esac`)
			}
			if err := m.writeJournal(object{deliveryKey: object{"commit": tc.commit}}); err != nil {
				t.Fatal(err)
			}
			if err := m.pass(); err != nil {
				t.Fatal(err)
			}
			checkDeliveryFailure(t, m, "anchor", tc.want)
			j, err := m.journal()
			if err != nil || text(obj(j[deliveryKey])["commit"]) != tc.commit {
				t.Fatal("unconfirmed commitment was discarded")
			}
		})
	}
}

func TestDeliveryRetriesKnownEnvelopeAfterMissedListing(t *testing.T) {
	sk, envelope := sealedDelivery(t)
	var second atomic.Bool
	var reads atomic.Int32
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list":
			if second.Load() {
				fmt.Fprint(w, `{"req":[],"res":[]}`)
			} else {
				deliveryList(w)
			}
		case "/req/" + deliveryKey:
			reads.Add(1)
			if second.Load() {
				json.NewEncoder(w).Encode(envelope)
			} else {
				w.WriteHeader(503)
			}
		default:
			w.WriteHeader(404)
		}
	})
	m.sk = sk
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	failures := m.failures()
	f := obj(failures[deliveryKey])
	if f == nil {
		t.Fatal("failed fetch was forgotten")
	}
	f["next_at"] = 0
	m.writeFailures(failures)
	second.Store(true)
	m = &miner{id: m.id, dir: m.dir, relay: m.relay, sk: sk, engine: m.engine, epochAt: time.Now(), done: map[string]bool{}}
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	j, err := m.journal()
	if err != nil || len(obj(j[deliveryKey])) == 0 || reads.Load() != 2 {
		t.Fatalf("missing envelope never retried after restart: reads=%d", reads.Load())
	}
	f = obj(m.failures()[deliveryKey])
	first := obj(f["first_failure"])
	if text(f["kind"]) != "deposit" || text(first["kind"]) != "fetch" || !strings.Contains(text(first["why"]), "503") || first["at"] == nil {
		t.Fatalf("first failed stage lost after restart: %v", first)
	}

}

func TestDeliveryJournalFailureBeforeDeposit(t *testing.T) {
	sk, envelope := sealedDelivery(t)
	var posts atomic.Int32
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/list":
			deliveryList(w)
		case "/req/" + deliveryKey:
			json.NewEncoder(w).Encode(envelope)
		default:
			posts.Add(1)
			w.WriteHeader(500)
		}
	})
	m.sk = sk
	// Block replacement after the initial read so only the journal write fails.
	m.journalNote = func(kind string, err *journalError) {
		if kind == "read" && err == nil {
			if err := os.Mkdir(filepath.Join(m.dir, journalName), 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := m.pass(); err == nil {
		t.Fatal("failed journal write reported success")
	}
	if posts.Load() != 0 || m.done[deliveryKey] {
		t.Fatal("unrecorded answer escaped")
	}
	checkDeliveryFailure(t, m, "journal", "journal")
}

func TestDeliveryAttemptLimitSurvivesStageChanges(t *testing.T) {
	t.Setenv("DENDRA_JOB_MAX_ATTEMPTS", "3")
	m := miner{dir: t.TempDir()}
	// The first counted failure was recorded by a kit that called the stage "inference".
	failures := object{deliveryKey: object{"kind": "inference", "why": "inference failed", "last_at": 1, "failures": 1, "counted": 1}}
	m.fail(failures, deliveryKey, "generation", "generation failed", true, nil)
	m.fail(m.failures(), deliveryKey, "fetch", "relay returned HTTP 503", false, nil)
	m.fail(m.failures(), deliveryKey, "embedding", "embedding failed", true, nil)
	final := obj(m.failures()[deliveryKey])
	total, _ := pythonInt(final["counted"])
	attempts, _ := pythonInt(final["failures"])
	if total != 3 || attempts != 1 || final["abandoned"] != true || failureDue(final) {
		t.Fatalf("stage change reset the job attempt limit: counted=%d stage attempts=%d refused=%v", total, attempts, final["abandoned"])
	}
}
