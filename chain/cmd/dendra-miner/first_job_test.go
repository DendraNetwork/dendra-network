//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/fit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// The child runs the installed entry point up to the identity boundary. Keep
// confinement and the process-wide settings out of the parent test process.
func firstPlacement(t *testing.T, endpoint, failure string) {
	dir := t.TempDir()
	write := func(name, body string) string {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	write("bench.conf", `chain_id=dendra
node=tcp://127.0.0.1:1
relay=http://127.0.0.1:1
`)
	netsigtest.Sign(t, dir, "bench")
	conf := write("miner.conf", `network=bench
models=text-a
judge=on
engine=`+endpoint)
	// The bench has already selected the card for model-init.
	models.ProcessGate()
	guard := serveGuard
	defer func() { serveGuard = guard }()
	effectiveUID = func() int { return 65532 }
	checked := false
	serveGuard = func(g selftest.Guard) int {
		g.Wait = 0
		var out strings.Builder
		code := g.Decide(&out, nil)
		if failure == "" {
			checked = code == selftest.GuardOK
		} else {
			checked = code == selftest.GuardUnmeasured && strings.Contains(out.String(), failure)
		}
		if !checked {
			t.Error(out.String())
		}
		// Stop before the real identity would be opened.
		return selftest.GuardUnmeasured
	}
	if runCLI([]string{"--config", conf, "--networks", dir, "--keydir", dir, "--id", "m1"}) != exitUnproven || !checked {
		t.Fatal("run did not check placement")
	}
}

// The fake CLI signs only the disposable relay fixture. The real client
// verifies each signature before posting the answer.
func firstSigner(t *testing.T, sign bool) string {
	key := secp256k1.GenPrivKeyFromSecret([]byte("first job fixture"))
	address, err := bech32.ConvertAndEncode("dendra", key.PubKey().Address())
	if err != nil {
		t.Fatal(err)
	}
	if sign {
		var doc struct{ Body struct{ Memo string } }
		if err := json.NewDecoder(os.Stdin).Decode(&doc); err != nil {
			t.Fatal(err)
		}
		msg, err := relay.SignBytes(doc.Body.Memo, address, 7, 3)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := key.Sign(msg)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf(`{"auth_info":{"signer_infos":[{"public_key":{"key":"%s"},"mode_info":{"single":{"mode":"SIGN_MODE_LEGACY_AMINO_JSON"}}}]},"signatures":["%s"]}`, base64.StdEncoding.EncodeToString(key.PubKey().Bytes()), base64.StdEncoding.EncodeToString(sig))
		fmt.Println()
	}
	return address
}

func TestFirstJob(t *testing.T) {
	switch flag.Arg(0) {
	case "sign":
		firstSigner(t, true)
		return
	case "bench":
	default:
		cmd := exec.Command(os.Args[0], "-test.run=^TestFirstJob$", "-test.v", "--", "bench")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + t.TempDir(), "DENDRA_KIT_COMPOSE=" + os.Getenv("DENDRA_KIT_COMPOSE")}
		out, err := cmd.CombinedOutput()
		t.Log(string(out))
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	for i, tc := range []struct {
		name          string
		engineContext int
		load          time.Duration
		proven        bool
		evicted       bool
		failure       string
	}{
		{"same context", fit.ContextTokens, 40 * time.Millisecond, true, false, ""},
		{"restored proof", 8192, 180 * time.Millisecond, true, false, ""},
		{"new proof", 8192, 180 * time.Millisecond, false, false, ""},
		{"evicted and registry changed", 2048, 40 * time.Millisecond, true, true, ""},
		{name: "load refused", failure: "HTTP 503"},
		{name: "missing placement", engineContext: 2048, failure: "not among the models"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newModelInitCase(t, "mainnet", "text-a")
			c.w.lib(c.tagA, c.hexA, c.srcA)
			sk, err := ecdh.X25519().GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			mark := func(event string) { t.Logf("%s %s", time.Since(start).Round(time.Millisecond), event) }
			var mu sync.Mutex
			var loaded, loads, probes, posts, lists int
			m := &miner{id: "m1", dir: t.TempDir(), relay: fmt.Sprintf("http://127.0.0.1:%d", 1234+i), done: map[string]bool{}}
			serve := func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.URL.Path == "/api/generate":
					if tc.failure == "HTTP 503" {
						w.WriteHeader(503)
						return
					}
					var req struct {
						Model, Prompt string
						Options       struct {
							Context int `json:"num_ctx"`
						}
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != "text-a" {
						t.Errorf("generation request: %+v, %v", req, err)
						w.WriteHeader(400)
						return
					}
					ctx := req.Options.Context
					if ctx == 0 {
						ctx = tc.engineContext
					}
					// This engine keeps one runner. Changing its context costs a full load.
					if ctx != loaded {
						loads++
						mark(fmt.Sprintf("load %d tokens", ctx))
						time.Sleep(tc.load)
						loaded = ctx
					}
					switch req.Prompt {
					case "":
						mark("empty prompt finished")
					case presence.ProbePrompt:
						probes++
						mark("presence generation")
					default:
						mark("job generation")
					}
					fmt.Fprint(w, `{"done":true,"response":"ready","prompt_eval_count":80,"prompt_eval_duration":100000000,"eval_count":1}`)
				case r.URL.Path == "/api/ps":
					if loaded == 0 || tc.failure != "" {
						fmt.Fprint(w, `{"models":[]}`)
						return
					}
					fmt.Fprint(w, `{"models":[{"model":"text-a:latest","size":100,"size_vram":100}]}`)
				case r.URL.Path == "/api/embeddings":
					mark("embedding")
					fmt.Fprint(w, `{"embedding":[0.5]}`)
				case r.URL.Path == "/admission/m1" && r.Method == "GET":
					fmt.Fprintf(w, `{"session":%q}`, deliveryHash)
				case r.URL.Path == "/admission/m1" || r.URL.Path == "/pub/m1":
					mark(r.URL.Path)
				case r.URL.Path == "/list":
					lists++
					mark("queue")
					fmt.Fprintf(w, `{"req":["w%d__m1"],"res":[]}`, lists)
				case strings.HasPrefix(r.URL.Path, "/req/"):
					sub, _, err := seal.Prompt(fmt.Sprintf("w%d", lists), sk.PublicKey().Bytes(), "Question")
					if err != nil {
						t.Error(err)
						return
					}
					json.NewEncoder(w).Encode(object{"client_eph_pk": hex.EncodeToString(sub.ClientEphPK), "nonce": hex.EncodeToString(sub.SealedPrompt.Nonce), "ct": hex.EncodeToString(sub.SealedPrompt.CT), "max_out": 20})
				case r.Method == "POST" && r.URL.Path == fmt.Sprintf("/res/w%d__m1", lists):
					posts++
					mark("signed deposit")
				default:
					http.NotFound(w, r)
				}
			}
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
				client, server := net.Pipe()
				go func() {
					defer server.Close()
					req, err := http.ReadRequest(bufio.NewReader(server))
					if err != nil {
						t.Error(err)
						return
					}
					defer req.Body.Close()
					w := httptest.NewRecorder()
					serve(w, req)
					res := w.Result()
					res.Close = true
					_ = res.Write(server)
				}()
				return client, nil
			}
			http.DefaultTransport = transport
			mark("engine started")
			c.run()
			if c.code != 0 {
				t.Fatal(c.out)
			}
			mark("model-init finished")
			firstPlacement(t, m.relay, tc.failure)
			if tc.failure != "" {
				return
			}
			mark("guard passed")
			m.mainnetWork, m.model, m.sk, m.address = true, "text-a", sk.Bytes(), firstSigner(t, false)
			m.engine = engine{Name: "ollama", Model: m.model, Endpoint: m.relay, EmbedMode: deployedEmbedMode, EmbedModel: deployedEmbedModel}
			wantContext, wantLoads := fit.ContextTokens, 1
			if tc.evicted {
				mu.Lock()
				loaded = 0
				mu.Unlock()
				wantContext, wantLoads = 8192, 2
			}
			m.serving.gate = &fixedGate{v: served(uint32(wantContext))}
			m.chain.ID, m.chain.ChainID = m.id, "dendra-bench"
			m.restoreEpoch(m.dir, m.chain.ChainID)
			m.vsk = ed25519.NewKeyFromSeed(make([]byte, 32))
			fakeCLI(t, fmt.Sprintf(`case "$1 $2 $3" in
 "query upgrade applied") echo '{"height":"10"}' ;;
 "query jobs get-miner") echo '{"miner":{"miner_id":"%s","creator":"%s","operator":"%s","enc_pubkey":"%x","vrf_pubkey":"%x"}}' ;;
 "query jobs get-avail-challenge") echo '{"challenge":"bench","epoch":"7","avail_epoch_blocks":"10"}' ;;
 "query jobs params") echo '{"params":{"avail_deadline_blocks":"10"}}' ;;
 "status "*) echo '{"sync_info":{"latest_block_height":"77"}}' ;;
 "tx jobs prove-availability") echo '{"txhash":"%s"}' ;;
 "query tx "*) echo '{"txhash":"%s","height":"78"}' ;;
 "query auth account") echo '{"account":{"account_number":"7","sequence":"3"}}' ;;
 "tx sign "*) "%s" -test.run=^TestFirstJob$ -- sign < "$3" | head -1 ;;
 *) exit 1 ;;
esac`, m.id, m.address, m.address, sk.PublicKey().Bytes(), m.vsk[32:], deliveryHash, deliveryHash, os.Args[0]))
			if tc.proven {
				receipt := `{"state":"proven","challenge":"bench","epoch":7,"txhash":"` + deliveryHash + `"}`
				if err := os.WriteFile(filepath.Join(m.dir, presence.RecordName), []byte(receipt), 0600); err != nil {
					t.Fatal(err)
				}
			}
			m.prover = m.newProver(func(name string, v map[string]any) { t.Log(name, v) })
			m.prover.Accepted = func(epoch, height uint64) { mark("presence confirmed") }
			gate := newRoleGate()
			p := new(seatProbe)
			opts := p.options(gate, true)
			opts.runJudge = func(ctx context.Context, beat func()) error { mark("judge started"); <-ctx.Done(); return nil }
			defer runTasks(t, judgeTasks(opts))()
			gate.decide(judgerole.On)
			boot := status.NewBootstrapDeposits()
			bootstrapRound(boot, m, &m.chain.Chain, hex.EncodeToString(sk.PublicKey().Bytes()), m.relaySigner(), time.Now(), mark)
			if !boot.Complete() {
				t.Fatal(boot.Pending())
			}
			for i := 1; i <= 2; i++ {
				if err := m.passHeld(context.Background(), pollWait); err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				got := posts
				mu.Unlock()
				if got != i {
					t.Fatalf("got %d deposits, want %d: %v", got, i, m.failures())
				}
				speed := m.engine.ReadingSpeed(time.Now())
				t.Logf("reading speed after job %d: %.0f", i, speed)
				if (speed == 0) != (tc.evicted && i == 1) {
					t.Fatalf("unexpected reading speed %v", speed)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if m.prover.Last != "bench" || (tc.proven && probes != 0) || (!tc.proven && probes != 1) {
				t.Fatalf("presence %q, probes %d", m.prover.Last, probes)
			}
			if loads != wantLoads || loaded != wantContext {
				t.Fatalf("got %d loads and %d tokens, want %d and %d", loads, loaded, wantLoads, wantContext)
			}
		})
	}
}
