package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/pseudonym"
)

const deliveryID = "w0123456789abcdef0123456789abcdef"

func deliveryGateway(t *testing.T, dir string, over ...map[string]string) *gateway {
	t.Helper()
	env := map[string]string{"DENDRA_WORKLOAD_GATE": "1", "DENDRA_WORKLOAD_FLOOR_UDNDR": "100000", "DENDRA_WORKLOAD_DAY_BUDGET_UDNDR": "50000000", "DENDRA_WORKLOAD_TOTAL_BUDGET_UDNDR": "10000000000", "DENDRA_FREE_TIER": "0", "DENDRA_DYN_PRICING": "0", "DENDRA_FEE": "2000", "DENDRA_GAS_RESERVE_UDNDR": "10", "DENDRA_MIN_GAS_PRICES": "0.001udndr", "DENDRA_API_KEY": "fixture-only-private-key"}
	for _, more := range over {
		for k, v := range more {
			env[k] = v
		}
	}
	cfg, err := loadConfig(envReader(env))
	if err != nil {
		t.Fatal(err)
	}
	cfg.homeDir = dir
	cfg.timeout = 1
	return newGateway(cfg, t.Logf)
}

func deliveryPost(t *testing.T, g *gateway, route string, prompts ...string) *httptest.ResponseRecorder {
	t.Helper()
	return deliveryRequest(t, g, route, 0, prompts...)
}

func deliveryRequest(t *testing.T, g *gateway, route string, until int64, prompts ...string) *httptest.ResponseRecorder {
	t.Helper()
	gen, err := journalGeneration(filepath.Join(g.cfg.homeDir, "workload-receipts"))
	if err != nil {
		t.Fatal(err)
	}
	prompt := "Six times seven?"
	if len(prompts) > 0 {
		prompt = prompts[0]
	}
	raw, _ := json.Marshal(map[string]any{"model": "bench-text", "max_tokens": 64, "messages": []map[string]string{{"role": "user", "content": prompt}}})
	r := httptest.NewRequest("POST", route, bytes.NewReader(raw))
	r.Header.Set("Authorization", "Bearer "+g.cfg.apiKey)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Content-Length", fmt.Sprint(r.ContentLength))
	r.Header.Set("X-Dendra-Job", deliveryID)
	r.Header.Set("X-Dendra-Journal", gen)
	r.Header.Set("X-Dendra-Fee", "100")
	r.Header.Set("X-Dendra-Gas", "10")
	if until > 0 {
		r.Header.Set("X-Dendra-Settlement-Until", fmt.Sprint(until))
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

// The only executable seen by the production transaction adapter is this local counter.
const deliveryCLI = `#!/bin/sh
set -eu
A=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
B=BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB
case "$1 $2" in
 "keys show") echo dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq; exit 0;;
 "query tx") h=42; [ "$3" != "$B" ] || h=43; echo '{"txhash":"'"$3"'","height":"'"$h"'","code":0,"tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"1"}]}}}}'; exit 0;;
esac
case "$1 $2 $3" in
 "query jobs params") echo '{"params":{"verification_mode":1,"enforce_model_registry":true}}';;
 "query modelregistry current-models") h=41; echo '{"height":"'"$h"'","work":[{"model":{"id":"bench-text","kind":"MODEL_KIND_TEXT","min_job_fee_udndr":"100","price_in_per_mtok_udndr":"1","price_out_per_mtok_udndr":"1"}}]}';;
 "query jobs assigned-committee") echo '{"members":["dm1"]}';;
 "query jobs list-miner") echo '{"miner":[{"miner_id":"dm1","operator":"o1","enc_pubkey":"'"$DENDRA_TEST_MINER_PUBLIC"'"}],"pagination":{}}';;
 "query jobs get-commit") echo '{"commit":{"result_commit":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}';;
 "query jobs get-beacon") echo '{"beacon":{"seed":"1234567890123456"}}';;
 "tx jobs open-job"|"tx jobs settle-semantic")
   case " $* " in *" --dry-run "*) echo 'gas estimate: 1000'; exit 0;; esac
   echo "$3" >> "$DENDRA_TEST_TX_LOG"
   h=$A; [ "$3" != settle-semantic ] || h=$B
   echo '{"txhash":"'"$h"'","code":0}';;
 *) echo "unexpected fixture query: $*" >&2; exit 2;;
esac
`

type paidBarrier struct {
	*networkJobs
	dir string
}

func (n paidBarrier) quickPriced(p string, f, l int64, c, m string, s int, meter *txMeter) (*jobResult, error) {
	r, err := n.networkJobs.quickPriced(p, f, l, c, m, s, meter)
	if err == nil && r != nil && r.Answer != nil && *r.Answer == "42" && r.Settle != nil && r.Settle.Settled {
		if err = os.WriteFile(filepath.Join(n.dir, "payment-complete"), []byte("answer=42 settled=true"), 0600); err != nil {
			return nil, err
		}
		time.Sleep(2 * time.Minute)
	}
	return r, err
}

func deliveryNetwork(t *testing.T, g *gateway, dir string, readable bool, answers ...string) *atomic.Int64 {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_TEST_MINER_PUBLIC", hex.EncodeToString(key.PublicKey().Bytes()))
	t.Setenv("DENDRA_TEST_TX_LOG", filepath.Join(dir, "ledger"))
	path := filepath.Join(dir, "dendrad")
	if err = os.WriteFile(path, []byte(deliveryCLI), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var mu sync.Mutex
	var reply []byte
	var readCount atomic.Int64
	relay := newRelayClient("http://relay.invalid", "", nil)
	relay.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/pub/"):
			json.NewEncoder(w).Encode(map[string]string{"pub": hex.EncodeToString(key.PublicKey().Bytes())})
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/req/"):
			var doc map[string]any
			if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
				t.Error(err)
				return
			}
			eph, err := hex.DecodeString(strField(doc, "client_eph_pk"))
			if err != nil {
				t.Error(err)
				return
			}
			pk, err := ecdh.X25519().NewPublicKey(eph)
			if err != nil {
				t.Error(err)
				return
			}
			secret, err := key.ECDH(pk)
			if err != nil {
				t.Error(err)
				return
			}
			aead, err := aesGCM(hkdfSha256Key(secret, []byte(deliveryID)))
			if err != nil {
				t.Error(err)
				return
			}
			nonce := make([]byte, aead.NonceSize())
			if _, err = rand.Read(nonce); err != nil {
				t.Error(err)
				return
			}
			answer := "42"
			if len(answers) > 0 {
				answer = answers[0]
			}
			encrypted := aead.Seal(nil, nonce, []byte(answer), []byte(deliveryID))
			promptNonce, _ := hex.DecodeString(strField(doc, "nonce"))
			proof, err := seal.SealProof(deliveryID, hkdfSha256Key(secret, []byte(deliveryID)), promptNonce, benchSalt)
			if err != nil {
				t.Error(err)
				return
			}
			reply, _ = json.Marshal(map[string]any{"proof": proof.Field(), "in_tok": 17, "out_tok": 2, "tokens_per_second": 7.5, "nonce": hex.EncodeToString(nonce), "ct": hex.EncodeToString(encrypted)})
		case strings.HasPrefix(r.URL.Path, "/res/") && len(reply) > 0:
			readCount.Add(1)
			if _, err := os.Stat(filepath.Join(dir, "relay-online")); !readable && err != nil {
				w.WriteHeader(503)
				return
			}
			w.Write(reply)
		default:
			http.NotFound(w, r)
		}
	}))
	cfg := g.cfg
	cfg.chainRead = "cli"
	cfg.relay = relay.base
	cfg.chainIDEnv = "workload-test"
	chain := newChainClient(cfg, t.Logf)
	g.payer = chain
	installSignerIndex(t, chain)
	n := &networkJobs{cfg: cfg, chain: chain, relay: relay, logf: t.Logf}
	if os.Getenv("DENDRA_TEST_DELIVERY_CHILD") != "" {
		g.jobs = paidBarrier{n, dir}
	} else {
		g.jobs = n
	}
	return &readCount
}

func TestSettleOnlyWithPrimaryAnswer(t *testing.T) {
	for _, readable := range []bool{true, false} {
		run := func(t *testing.T) {
			dir := t.TempDir()
			g := deliveryGateway(t, dir)
			reads := deliveryNetwork(t, g, dir, readable)
			res := deliveryPost(t, g, workloadPath)
			raw, err := os.ReadFile(filepath.Join(dir, "ledger"))
			if err != nil {
				t.Fatal(err, res.Body.String())
			}
			ledger := strings.Fields(string(raw))
			t.Logf("HTTP=%d answer42=%t relay_result_reads=%d ledger=%v", res.Code, strings.Contains(res.Body.String(), `"content":"42"`), reads.Load(), ledger)
			if reads.Load() == 0 || len(ledger) == 0 || ledger[0] != "open-job" {
				t.Fatal("fixture incomplete", res.Body.String())
			}
			if readable && (res.Code != 200 || !strings.Contains(res.Body.String(), `"content":"42"`) || len(ledger) != 2) {
				t.Fatal("control failed", res.Body.String())
			}
			if readable {
				restarted := deliveryGateway(t, dir)
				recovered := deliveryPost(t, restarted, "/internal/workload/reconcile")
				replay := deliveryPost(t, restarted, workloadPath)
				observed, err := os.ReadFile(filepath.Join(dir, "ledger"))
				if err != nil || replay.Code != 200 || recovered.Code != 200 || !bytes.Equal(replay.Body.Bytes(), res.Body.Bytes()) || !bytes.Equal(recovered.Body.Bytes(), res.Body.Bytes()) || !bytes.Equal(observed, raw) {
					t.Fatal("completed receipt did not survive replay", err, recovered.Code, replay.Code)
				}
				t.Log("completed receipt: recovery=200 replay=200 identical_answer=true extra_broadcasts=0")
			}
			if !readable && len(ledger) > 1 {
				t.Fatal("private settlement issued before any answer was received")
			}
			if !readable {
				if res.Code != 202 {
					t.Fatal("primary answer was not left pending", res.Code)
				}
				if err := os.WriteFile(filepath.Join(dir, "relay-online"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				restarted := newGateway(g.cfg, t.Logf)
				restarted.payer.http.Transport = g.payer.http.Transport
				restarted.jobs.(*networkJobs).relay.http.Transport = g.jobs.(*networkJobs).relay.http.Transport
				recovered := deliveryPost(t, restarted, "/internal/workload/reconcile")
				replay := deliveryPost(t, restarted, workloadPath)
				calls, err := os.ReadFile(filepath.Join(dir, "ledger"))
				if err != nil || recovered.Code != 200 || !strings.Contains(recovered.Body.String(), `"content":"42"`) || !bytes.Equal(recovered.Body.Bytes(), replay.Body.Bytes()) || string(calls) != "open-job\nsettle-semantic\n" {
					t.Fatalf("late primary answer was not recovered exactly once: %s %s", recovered.Body, calls)
				}
			}
		}
		t.Run(fmt.Sprintf("readable_%v", readable), func(t *testing.T) { synctest.Test(t, run) })
	}
}

func TestPaidAnswerSurvivesRestart(t *testing.T) {
	if dir := os.Getenv("DENDRA_TEST_DELIVERY_CHILD"); dir != "" {
		g := deliveryGateway(t, dir)
		deliveryNetwork(t, g, dir, true)
		res := deliveryPost(t, g, workloadPath)
		t.Fatalf("simulated dispatch escaped barrier: %d %s", res.Code, res.Body.String())
	}
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	cmd := exec.Command(os.Args[0], "-test.run=^TestPaidAnswerSurvivesRestart$", "-test.v")
	cmd.Env = append(os.Environ(), "DENDRA_TEST_DELIVERY_CHILD="+dir)
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := false
	defer func() {
		if !done {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "payment-complete")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			cmd.Wait()
			done = true
			t.Fatal("no confirmed result before crash", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	concurrent := deliveryPost(t, g, workloadPath)
	if concurrent.Code != 202 {
		t.Fatal("second process entered pay path", concurrent.Code)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	done = true
	recovered := deliveryPost(t, g, "/internal/workload/reconcile")
	replay := deliveryPost(t, g, workloadPath)
	raw, err := os.ReadFile(filepath.Join(dir, "ledger"))
	if err != nil {
		t.Fatal(err)
	}
	ledger := strings.Fields(string(raw))
	t.Logf("before_kill=answer42_and_settled concurrent=%d recovery=%d replay=%d answer_recovered=%v ledger=%v", concurrent.Code, recovered.Code, replay.Code, strings.Contains(recovered.Body.String(), `"content":"42"`), ledger)
	if len(ledger) != 2 || ledger[0] != "open-job" || ledger[1] != "settle-semantic" {
		t.Fatal("unexpected transaction count", ledger)
	}
	if recovered.Code != 200 || replay.Code != 200 || !bytes.Equal(replay.Body.Bytes(), recovered.Body.Bytes()) || !strings.Contains(recovered.Body.String(), `"content":"42"`) {
		t.Error("confirmed paid answer missing after restart", recovered.Body.String())
	}
	jobDir := filepath.Join(dir, "workload-receipts", deliveryID)
	if err = os.WriteFile(filepath.Join(jobDir, ".writing-orphan"), []byte("42"), 0600); err != nil {
		t.Fatal(err)
	}
	ack := deliveryPost(t, g, "/internal/workload/ack")
	replay = deliveryPost(t, g, workloadPath)
	contents, err := os.ReadDir(jobDir)
	if ack.Code != 200 || replay.Code != 410 || strings.Contains(replay.Body.String(), `"content"`) || err != nil || len(contents) != 1 || contents[0].Name() != "reply" {
		t.Fatal("acknowledged answer was not purged", replay.Body, contents, err)
	}

}

// Lose the registry read after the job has returned to the response builder.
type registryAfterDelivery struct {
	*networkJobs
	finished bool
}

func (n *registryAfterDelivery) registryEnforced() (bool, error) {
	if n.finished {
		return false, fmt.Errorf("registry offline")
	}
	return n.networkJobs.registryEnforced()
}
func (n *registryAfterDelivery) quickPriced(p string, f, l int64, c, m string, s int, meter *txMeter) (*jobResult, error) {
	result, err := n.networkJobs.quickPriced(p, f, l, c, m, s, meter)
	n.finished = true
	return result, err
}
func TestPaidAnswerRetainsModel(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	g.cfg.exposeMeta = false
	g.jobs = &registryAfterDelivery{networkJobs: g.jobs.(*networkJobs)}
	reply := deliveryPost(t, g, workloadPath)
	var doc struct {
		Workload workloadReceipt
		Dendra   struct {
			Job string `json:"job_id"`
		}
		Model   string
		Choices []completionChoice
	}
	if err := json.Unmarshal(reply.Body.Bytes(), &doc); err != nil || reply.Code != 200 || len(doc.Choices) != 1 || doc.Choices[0].Message.Content != "42" || doc.Model != "bench-text" || doc.Workload.Model != doc.Model || doc.Dendra.Job != deliveryID {
		t.Fatalf("paid observation lost its model: %d %s", reply.Code, reply.Body)
	}
}

func TestPrivateScreenPrecedesSettlement(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	g.filter.cfg.screenOutput = true
	g.filter.cfg.patterns = []compiledPattern{{cat: "fixture", re: regexp.MustCompile("^42$")}}
	out := deliveryPost(t, g, workloadPath)
	recovered := deliveryPost(t, g, "/internal/workload/reconcile")
	ledger, err := os.ReadFile(filepath.Join(dir, "ledger"))
	if err != nil || string(ledger) != "open-job\n" || out.Code != 403 || !strings.Contains(out.Body.String(), "illegal_content") || !bytes.Equal(out.Body.Bytes(), recovered.Body.Bytes()) {
		t.Fatalf("unaccepted output reached settlement or replay: %s %s", ledger, out.Body)
	}
}

func TestPrivateTimingAndTokenReceipt(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	start := time.Now()
	res := deliveryPost(t, g, workloadPath)
	for _, raw := range [][]byte{res.Body.Bytes(), deliveryPost(t, g, "/internal/workload/reconcile").Body.Bytes()} {
		var doc struct {
			Workload struct {
				First *time.Time `json:"first_token_at"`
				In    *int       `json:"input_tokens"`
				Out   *int       `json:"output_tokens"`
				Speed *float64   `json:"tokens_per_second"`
				Miner string     `json:"miner_id"`
			}
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		r := doc.Workload
		if r.First == nil || r.First.Before(start) || r.First.After(time.Now()) || r.In == nil || *r.In != 17 || r.Out == nil || *r.Out != 2 || r.Speed == nil || *r.Speed != 7.5 || r.Miner != "dm1" {
			t.Fatalf("incomplete primary measurements: %s", raw)
		}
	}
}

func TestLatePrimarySettlement(t *testing.T) {
	for _, scenario := range []string{"initial_wait", "checktx_then_paid", "pruned_reservation", "changed_gas", "expired_authorization", "advanced_before_simulation", "gas_mismatch", "budget_lost_during_simulation", "unreadable_budget", "gas_short", "attempt_limit"} {
		run := func(t *testing.T) {
			dir := t.TempDir()
			g := deliveryGateway(t, dir)
			deliveryNetwork(t, g, dir, true)
			idx := installSignerIndex(t, g.payer)
			cli := filepath.Join(dir, "dendrad")
			script := strings.Replace(deliveryCLI, "case \" $* \" in *\" --dry-run \"*) echo", "case \" $* \" in *\" --dry-run \"*) echo \"$3\" >> \"$DENDRA_TEST_TX_LOG.dry\"; echo", 1)
			if scenario == "advanced_before_simulation" {
				script = strings.Replace(script, "h=41; echo", `touch "$DENDRA_TEST_TX_LOG.advanced"; h=44; echo`, 1)
			}
			if scenario == "budget_lost_during_simulation" {
				script = strings.Replace(script, `echo "$3" >> "$DENDRA_TEST_TX_LOG.dry"`, `touch "$DENDRA_TEST_TX_LOG.unreadable"; echo "$3" >> "$DENDRA_TEST_TX_LOG.dry"`, 1)
			}
			if scenario == "checktx_then_paid" {
				script = strings.Replace(script, `echo "$3" >> "$DENDRA_TEST_TX_LOG"`, `if [ "$3" = settle-semantic ] && [ ! -e "$DENDRA_TEST_TX_LOG.refused" ]; then touch "$DENDRA_TEST_TX_LOG.refused"; echo '{"txhash":"'"$B"'","code":32,"raw_log":"incorrect account sequence"}'; exit 0; fi
   echo "$3" >> "$DENDRA_TEST_TX_LOG"`, 1)
				script = strings.Replace(script, `"query jobs params")`, `"query jobs get-job") echo '{"job":{"job_id":"w0123456789abcdef0123456789abcdef","state":"open"}}';;
 "query jobs params")`, 1)
			}
			if err := os.WriteFile(cli, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ledger := filepath.Join(dir, "ledger")
			root := filepath.Join(dir, "workload-receipts")
			if scenario == "checktx_then_paid" {
				reply := deliveryPost(t, g, workloadPath)
				signed, _ := os.ReadFile(ledger)
				if string(signed) != "open-job\nsettle-semantic\n" || !strings.Contains(reply.Body.String(), `"settlement_retries":0`) {
					t.Fatalf("lost existing retry after a confirmed refusal: %s %s", signed, reply.Body)
				}
				return
			}
			if scenario == "initial_wait" {
				idx.missingPrimary = true
				reply := deliveryPost(t, g, workloadPath)
				dry, _ := os.ReadFile(ledger + ".dry")
				if reply.Code != 200 || string(dry) != "open-job\n" || !strings.Contains(reply.Body.String(), "waiting for primary commit") {
					t.Fatalf("dry run before primary commit or lost answer: %s %s", dry, reply.Body)
				}
				// The commit lands in a new block after midnight. The opening stays on the previous day.
				midnight := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
				time.Sleep(time.Until(midnight))
				idx.missingPrimary = false
				idx.height, idx.headTime = 44, midnight
				if err := os.WriteFile(cli, []byte(strings.Replace(script, "h=41; echo", "h=44; echo", 1)), 0700); err != nil {
					t.Fatal(err)
				}
				reply = deliveryRequest(t, g, "/internal/workload/settle", idx.height+2)
				signed, _ := os.ReadFile(ledger)
				if reply.Code != 200 || string(signed) != "open-job\nsettle-semantic\n" {
					t.Fatalf("first proven commit did not settle: %s %s", signed, reply.Body)
				}
				return
			}
			if _, err := journalGeneration(root); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, deliveryID), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(ledger, []byte("open-job\n"), 0600); err != nil {
				t.Fatal(err)
			}
			retries := 0
			if scenario == "attempt_limit" {
				retries = workloadbudget.PricedSettlements + 1
			}
			receipt := workloadReceipt{JobID: deliveryID, OpenUntil: 40, DebitUntil: 40, Miner: "dm1", Model: "bench-text", Hashes: []string{strings.Repeat("A", 64)}, Retries: &retries, Message: "the dry run of settle-semantic gave no gas estimate, nothing was sent: primary commit missing -> optimistic settlement impossible"}
			body, err := json.Marshal(map[string]any{"workload": receipt, "model": "bench-text", "dendra": map[string]string{"job_id": deliveryID}, "choices": []completionChoice{{Message: choiceMessage{Role: "assistant", Content: "42"}}}})
			if err != nil {
				t.Fatal(err)
			}
			if err = storeReply(filepath.Join(root, deliveryID), workloadReply{200, body}); err != nil {
				t.Fatal(err)
			}
			book := reservationBook{Version: 5, Jobs: map[string]signerReservation{}}
			if scenario == "changed_gas" {
				book.Jobs[deliveryID] = signerReservation{Address: signerAddress, Job: deliveryID, Day: time.Now().UTC().Format(time.DateOnly), Fee: 100, Gas: 9, Head: 40, Until: 40, Calls: 1}
			}
			if err = storeJournalJSON(root, "budget", book); err != nil {
				t.Fatal(err)
			}
			g.cfg.dayBudget = 111
			if scenario == "gas_short" {
				g.cfg.dayBudget--
			}
			idx.unavailable = scenario == "unreadable_budget"
			if scenario == "gas_mismatch" {
				g.cfg.gasReserve = 11
				g.cfg.dayBudget = 112
			}
			until := idx.height + 2
			if scenario == "expired_authorization" {
				until = idx.height
			}
			for range 2 {
				deliveryRequest(t, g, "/internal/workload/settle", until)
			}
			if scenario == "budget_lost_during_simulation" {
				first, _ := os.ReadFile(ledger)
				if string(first) != "open-job\n" {
					t.Fatal("signed with unreadable budget")
				}
				if err := os.Remove(ledger + ".unreadable"); err != nil {
					t.Fatal(err)
				}
				idx.height = 44
				if err := os.WriteFile(cli, []byte(strings.Replace(deliveryCLI, "h=41; echo", "h=44; echo", 1)), 0700); err != nil {
					t.Fatal(err)
				}
				deliveryRequest(t, g, "/internal/workload/settle", idx.height+2)
				last, _ := os.ReadFile(ledger)
				if string(last) != "open-job\nsettle-semantic\n" {
					t.Fatalf("did not resume after budget became readable: %s", last)
				}
				return
			}
			if scenario == "advanced_before_simulation" {
				if dry, err := os.ReadFile(ledger + ".dry"); err == nil && len(dry) > 0 {
					t.Fatal("simulated after the authorized height")
				}
			}
			if scenario == "expired_authorization" {
				book, err := readBook(root)
				if err != nil || len(book.Jobs) != 0 {
					t.Fatal("late settlement admitted an expired authorization")
				}
			}
			signed, _ := os.ReadFile(ledger)
			if scenario == "pruned_reservation" || scenario == "changed_gas" {
				r, err := readJobReservation(root, deliveryID)
				if string(signed) != "open-job\nsettle-semantic\n" || err != nil || r.Calls != 2 || r.Until != 43 {
					t.Fatalf("late settlement did not reserve and sign once: %q %+v %v", signed, r, err)
				}
				reply := deliveryPost(t, g, "/internal/workload/reconcile")
				if !strings.Contains(reply.Body.String(), `"settlement_retries":1`) || !strings.Contains(reply.Body.String(), `"content":"42"`) {
					t.Fatal(reply.Body.String())
				}
			} else if string(signed) != "open-job\n" {
				t.Fatalf("uncovered settlement signed: %s", signed)
			}
		}
		t.Run(scenario, func(t *testing.T) { synctest.Test(t, run) })
	}
}

func TestPendingAnswerSettlesWithPrunedReservation(t *testing.T) {
	synctest.Test(t, pendingAnswerSettlesWithPrunedReservation)
}

func pendingAnswerSettlesWithPrunedReservation(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, false)
	idx := installSignerIndex(t, g.payer)
	if reply := deliveryPost(t, g, workloadPath); reply.Code != http.StatusAccepted {
		t.Fatalf("opening did not leave a pending answer: %d %s", reply.Code, reply.Body)
	}
	root := filepath.Join(dir, "workload-receipts")
	idx.height = 45
	book, err := readBook(root)
	if err != nil || len(book.Jobs) != 1 {
		t.Fatalf("opening lacked its initial reservation: %+v %v", book, err)
	}
	h, err := g.payer.budgetSnapshot(signerAddress, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = g.payer.available(root, book, h, signerAddress, "other", 1); err != nil || len(book.Jobs) != 0 {
		t.Fatalf("expired pending journal held a signer place: %+v %v", book, err)
	}
	if err := storeJournalJSON(root, "budget", book); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "relay-online"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	b := lateBench{cli: filepath.Join(dir, "dendrad")}
	b.cliAt(t, "45", nil)
	reply := deliveryRequest(t, g, "/internal/workload/settle", 47)
	raw, _ := os.ReadFile(filepath.Join(dir, "ledger"))
	if reply.Code != 200 || !strings.Contains(reply.Body.String(), "42") || string(raw) != "open-job\nsettle-semantic\n" {
		t.Fatalf("late settlement did not deliver the answer and pay: %d %s, ledger %q", reply.Code, reply.Body, raw)
	}
}

func TestPendingJournalGuards(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	installSignerIndex(t, g.payer)
	root := filepath.Join(dir, "workload-receipts")
	if err := os.MkdirAll(filepath.Join(root, deliveryID), 0700); err != nil {
		t.Fatal(err)
	}
	generation, err := journalGeneration(root)
	if err != nil {
		t.Fatal(err)
	}
	p := pendingResult{Job: deliveryID, Model: "bench-text", Primary: "dm1", Committee: []string{"dm1"},
		Key: make([]byte, 32), Fee: 100, Limit: 64, OpenUntil: 41, Opening: workloadReceipt{DebitUntil: 43}}
	if err := p.save(dir); err != nil {
		t.Fatal(err)
	}

	t.Run("read_only", func(t *testing.T) {
		reads := 0
		relay := newRelayClient("http://relay.invalid", "", nil)
		relay.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads++
			http.NotFound(w, r)
		}))
		g.jobs = &networkJobs{cfg: g.cfg, chain: g.payer, relay: relay, logf: t.Logf}
		for _, tc := range []struct {
			header    string
			wantReads int
		}{{"1", 0}, {"", 1}} {
			reads = 0
			req := httptest.NewRequest(http.MethodPost, "/internal/workload/reconcile", nil)
			req.Header.Set("Authorization", "Bearer "+g.cfg.apiKey)
			req.Header.Set("X-Dendra-Journal", generation)
			req.Header.Set("X-Dendra-Job", deliveryID)
			if tc.header != "" {
				req.Header.Set("X-Dendra-Read-Only", tc.header)
			}
			out := httptest.NewRecorder()
			g.ServeHTTP(out, req)
			if out.Code != http.StatusAccepted || reads != tc.wantReads {
				t.Fatalf("read-only header %q: HTTP %d, relay reads=%d, want %d", tc.header, out.Code, reads, tc.wantReads)
			}
		}
	})
	t.Run("debit_window", func(t *testing.T) {
		for _, head := range []int64{p.OpenUntil, p.Opening.DebitUntil, p.Opening.DebitUntil + 1} {
			want := head > p.Opening.DebitUntil
			done, err := quiescent(root, deliveryID, head)
			if err != nil || done != want {
				t.Fatalf("height %d: pending journal quiescent=%v, want %v, error=%v", head, done, want, err)
			}
			if err := checkPriorReceipts(root, "", head); (err == nil) != want {
				t.Fatalf("height %d: prior journal release=%v, want %v", head, err, want)
			}
		}
	})
}

func TestPendingAnswerAfterUpgrade(t *testing.T) {
	// The v1.0.5 writer encoded every pendingResult field, including a null DrawTime.
	const oldPending = `{"Job":"` + deliveryID + `","Model":"bench-text","Primary":"dm1","Beacon":"",
		"Committee":["dm1"],"Key":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","Fee":100,
		"Input":5,"Limit":64,"OpenUntil":41,"DrawTime":null,"Opening":{"job_id":"` + deliveryID + `"}}`
	key := make([]byte, 32)
	promptNonce := bytes.Repeat([]byte{1}, 12)
	for _, tc := range []struct {
		name, record                   string
		versioned, reflected, readable bool
	}{
		{"v105_padded", "v105", false, false, true},
		{"v105_versioned", "v105", true, false, false},
		{"prior_versioned", "prior", true, false, true},
		{"prior_reflected", "prior", false, true, false},
		{"prior_null", "prior_null", false, false, false},
		{"current_versioned", "current", true, false, true},
		{"current_null", "current", false, false, false},
		{"current_field_lost", "current_field_lost", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			root := filepath.Join(home, "workload-receipts")
			dir := filepath.Join(root, deliveryID)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := storeJournalJSON(root, "budget", reservationBook{Version: 5, Jobs: map[string]signerReservation{}}); err != nil {
				t.Fatal(err)
			}
			switch tc.record {
			case "current", "current_field_lost":
				p := pendingResult{Job: deliveryID, Model: "bench-text", Primary: "dm1", Committee: []string{"dm1"},
					Key: key, Fee: 100, Input: 5, Limit: 64, OpenUntil: 41}
				if tc.versioned {
					p.PromptNonce = promptNonce
				}
				if err := p.save(home); err != nil {
					t.Fatal(err)
				}
				if tc.record == "current_field_lost" {
					path := filepath.Join(dir, "reply")
					raw, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					field := []byte(`"PromptNonce":null,`)
					if !bytes.Contains(raw, field) {
						t.Fatal("the current writer did not persist its missing nonce")
					}
					raw = bytes.Replace(raw, field, nil, 1)
					if err := os.WriteFile(path, raw, 0600); err != nil {
						t.Fatal(err)
					}
				}
			default:
				pending := oldPending
				if tc.record == "prior" {
					pending = `{"PromptNonce":"AQEBAQEBAQEBAQEB",` + oldPending[1:]
				} else if tc.record == "prior_null" {
					pending = `{"PromptNonce":null,` + oldPending[1:]
				}
				record := struct {
					workloadReply
					Pending json.RawMessage `json:"pending"`
				}{waitingReply(), json.RawMessage(pending)}
				if err := storeJournalJSON(dir, "reply", record); err != nil {
					t.Fatal(err)
				}
			}

			a, err := aesGCM(key)
			if err != nil {
				t.Fatal(err)
			}
			answer, err := pseudonym.Pad([]byte("forty two"))
			if err != nil {
				t.Fatal(err)
			}
			nonce := bytes.Repeat([]byte{2}, a.NonceSize())
			if tc.reflected {
				nonce = promptNonce
			}
			aad := []byte(deliveryID)
			if tc.versioned {
				aad = append([]byte("dendra/answer/v1\x00"+deliveryID), promptNonce...)
			}
			ct := a.Seal(nil, nonce, answer, aad)
			g := deliveryGateway(t, home)
			installSignerIndex(t, g.payer)
			relay := newRelayClient("http://relay.invalid", "", nil)
			relay.http.Transport = fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]string{"nonce": hex.EncodeToString(nonce), "ct": hex.EncodeToString(ct)})
			}))
			g.jobs = &networkJobs{cfg: g.cfg, chain: g.payer, relay: relay, logf: t.Logf}
			reply := deliveryPost(t, g, "/internal/workload/reconcile")
			if tc.readable {
				if reply.Code != http.StatusOK || !strings.Contains(reply.Body.String(), `"content":"forty two"`) {
					t.Fatalf("resume returned %d %s", reply.Code, reply.Body)
				}
			} else if reply.Code != http.StatusAccepted || !strings.Contains(reply.Body.String(), "waiting for primary answer") {
				t.Fatalf("expected to keep waiting, got %d %s", reply.Code, reply.Body)
			}
		})
	}
}
