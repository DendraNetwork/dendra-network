package main

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// Bench of the settlement queue: the answer of a free question leaves first, its miner is paid
// after. The chain is a folder that a fake dendrad reads and writes (one file per job, one log
// line per broadcast), so it outlives a gateway that is killed; the gateway reads it over REST, as
// on the host. The relay holds a miner that answers at once, under the session key of the question.

const (
	settleBenchAddr = signerAddress
	openGasPaid     = 612 // the fee the fake chain reads back for an opening
	settleGasPaid   = 400 // and for a settlement, accepted or failed
)

const settleBenchChain = `#!/bin/sh
D="$DENDRA_BENCH_CHAIN"
OPENED=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
SETTLED=BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB
FAILED=CCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC
EXPIRED=DDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDDD
dry=""; after=""; jid=""; unordered=""
absent() { echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1; }
# With a "block" file, a length in seconds, the key signs one transaction a block, and as many
# unordered ones as it likes.
taken() {
  [ -f "$D/block" ] && [ -z "$unordered" ] || return 1
  now=$(( $(date +%s) / $(cat "$D/block") ))
  [ "$(cat "$D/last" 2>/dev/null)" = "$now" ] && return 0
  [ -n "$dry" ] || echo "$now" > "$D/last"
  return 1
}
for a in "$@"; do
  if [ -n "$after" ] && [ -z "$jid" ]; then jid="$a"; fi
  case "$a" in --) after=1 ;; --dry-run) dry=1 ;; --unordered) unordered=1 ;; esac
done
[ "$1 $2" != "tx jobs" ] || echo "$*" >> "$D/argv"
[ "$1 $2" = "tx jobs" ] && [ -f "$D/start" ] && sleep "$(cat "$D/start")" # what a real dendrad takes to start
if [ "$1 $2" = "tx jobs" ] && taken; then
  [ -z "$dry" ] || { echo "account sequence mismatch, expected 6, got 5" >&2; exit 1; }
  echo '{"txhash":"'$FAILED'","code":32,"codespace":"sdk","raw_log":"account sequence mismatch, expected 6, got 5"}'; exit 0
fi
case "$1 $2 $3" in
  "keys show "*) echo ` + settleBenchAddr + ` ;;
  "query bank balance") echo '{"balance":{"denom":"udndr","amount":"10000000"}}' ;;
  "query jobs params") echo '{"params":{"verification_mode":1,"enforce_model_registry":false}}' ;;
  "query jobs assigned-committee") [ -f "$D/undrawn" ] && exit 1; echo '{"members":["dm1"]}' ;;
  "query jobs list-miner") echo '{"miner":[{"miner_id":"dm1","operator":"o1","enc_pubkey":"'"$DENDRA_BENCH_PUB"'"}],"pagination":{}}' ;;
  "query jobs get-beacon") echo '{"beacon":{"job_id":"'"$4"'","seed":"1234567890123456"}}' ;;
  "query jobs get-commit") [ -f "$D/commit-$4" ] && { cat "$D/commit-$4"; exit 0; }
    [ -f "$D/commit" ] || absent; echo '{"commit":{"job_id":"'"$4"'","result_commit":"abc"}}' ;;
  "query jobs get-job")
    [ -f "$D/unreadable" ] && exit 1
    s=$(cat "$D/job-$4") || absent
    echo '{"job":{"job_id":"'"$4"'","state":"'"$s"'"}}' ;;
  "query tx "*)
    fee=400; code=0
    [ "$3" = "$OPENED" ] && fee=612
    [ "$3" = "$FAILED" ] && code=5
    [ "$3" = "$EXPIRED" ] && code=42
    [ "$3" = "$SETTLED" ] && [ -f "$D/unseen" ] && absent
    [ "$3" = "$SETTLED" ] && [ -f "$D/turned" ] && code=5
    echo '{"txhash":"'"$3"'","height":"9","codespace":"'"$(cat "$D/codespace" 2>/dev/null || echo sdk)"'","code":'$code',"tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"'$fee'"}]}}}}' ;;
  "tx jobs open-job")
    if [ -n "$dry" ]; then echo "gas estimate: 30000"; exit 0; fi
    printf open > "$D/job-$jid"; echo "open $jid" >> "$D/log"
    echo '{"txhash":"'$OPENED'","code":0}' ;;
  "tx jobs settle-semantic")
    if [ -n "$dry" ]; then
      [ -f "$D/commit" ] || { echo "primary commit missing" >&2; exit 1; }
      [ "$(cat "$D/job-$jid")" = open ] || { echo "job already settled" >&2; exit 1; }
      [ -f "$D/refuse" ] && { echo "refused at the dry run" >&2; exit 1; }
      [ -f "$D/cut" ] && { echo "gas estimate: 30000"; printf x > "$0"; exit 0; } # the next command does not start
      echo "gas estimate: 30000"; exit 0
    fi
    if [ -f "$D/full" ]; then
      echo "refused $jid" >> "$D/log"
      echo '{"txhash":"'$FAILED'","code":20,"codespace":"sdk","raw_log":"mempool is full"}'; exit 0
    fi
    echo "settle $jid" >> "$D/log"
    sleep "$(cat "$D/slow" 2>/dev/null || echo 0)"
    if [ -f "$D/broken" ]; then echo "Error: post failed: EOF" >&2; exit 1; fi
    if [ -f "$D/fail" ]; then echo '{"txhash":"'$FAILED'","code":0}'; exit 0; fi
    if [ -f "$D/expire" ]; then echo '{"txhash":"'$EXPIRED'","code":0}'; exit 0; fi
    if [ "$(cat "$D/job-$jid")" = open ] && [ ! -f "$D/lost" ]; then
      printf open+paid+optimistic > "$D/job-$jid"; echo "paid $jid" >> "$D/log"
    fi
    echo '{"txhash":"'$SETTLED'","code":0}' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`

type settleBench struct {
	t   *testing.T
	dir string
	g   *gateway
	log syncBuf

	stop context.CancelFunc // the gateway stops, as on SIGTERM; the end of the test does it too

	mu       sync.Mutex
	silent   bool                   // the miner answers nothing
	failing  func(path string) bool // the reads the node answers with a 503
	landing  func()                 // what happens on the chain just before its last block is read
	text     string                 // what it answers
	refuse   int                    // deposits the relay still refuses
	deposits []time.Time
}

// newSettleBench starts a gateway on the chain and the home of dir, which a second call resumes.
func newSettleBench(t *testing.T, dir string, over map[string]string) *settleBench {
	t.Helper()
	return startSettleBench(t, dir, over, false)
}

// A test clock advances when every goroutine is waiting. Keep both HTTP handlers
// on that clock, since a socket read can be unblocked outside the test.
func clockedSettlement(t *testing.T, name string, run func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, run) })
}

func startSettleBench(t *testing.T, dir string, over map[string]string, inProcess bool) *settleBench {
	t.Helper()
	b := &settleBench{t: t, dir: dir, text: "the answer"}
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{bin, b.chainFile(""), filepath.Join(dir, "home")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A command of a gateway just killed may still be starting from this file, which then stays as it is.
	if err := os.WriteFile(filepath.Join(bin, "dendrad"), []byte(settleBenchChain), 0700); err != nil && !errors.Is(err, syscall.ETXTBSY) {
		t.Fatal(err)
	}
	miner, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DENDRA_BENCH_CHAIN", b.chainFile(""))
	t.Setenv("DENDRA_BENCH_PUB", hex.EncodeToString(miner.PublicKey().Bytes()))
	relayURL, nodeURL := "http://relay.invalid", "http://node.invalid"
	if !inProcess {
		relay := httptest.NewServer(b.relayOf(miner))
		t.Cleanup(relay.Close)
		node := httptest.NewServer(http.HandlerFunc(b.rest))
		t.Cleanup(node.Close)
		relayURL, nodeURL = relay.URL, node.URL
	}
	salt := filepath.Join(dir, "salt")
	if err := os.WriteFile(salt, []byte(strings.Repeat("s", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"DENDRA_IP_SALT_FILE": salt, "DENDRA_FREE_TIER": "1", "DENDRA_OUT_ALLOW": "32", "DENDRA_REST_URL": nodeURL,
		"DENDRA_FREE_UDNDR_DAY": "1000000", "DENDRA_FREE_MAX_FEE_UDNDR": "20000",
		"DENDRA_QUOTA_FILE": filepath.Join(dir, "quota.json"), "DENDRA_HOME": filepath.Join(dir, "home"),
		"DENDRA_FREE_POW_BITS": "8", "DENDRA_GAS_RESERVE_UDNDR": "700", "DENDRA_MIN_GAS_PRICES": "0.01udndr",
		"DENDRA_FREE_KEYS_IP": "100", "DENDRA_FREE_KEYS_NET48": "100", "DENDRA_FREE_TOK_IP": "1000000",
		"DENDRA_RELAY": relayURL, "DENDRA_TIMEOUT": "20",
	}
	for k, v := range over {
		env[k] = v
	}
	cfg, err := loadConfig(envReader(env))
	if err != nil {
		t.Fatal(err)
	}
	b.g = newGateway(cfg, b.log.logf)
	if inProcess {
		b.g.payer.http.Transport = fixtureTransport(http.HandlerFunc(b.rest))
		b.g.jobs.(*networkJobs).relay.http.Transport = fixtureTransport(b.relayOf(miner))
	}
	b.g.payer.chainIDv, b.g.filter, b.g.gwAddr = "dendra-bench", nil, settleBenchAddr
	b.g.payer.stopping, b.stop = context.WithCancel(context.Background())
	t.Cleanup(func() { b.stop(); noPaymentLeft(t) })
	if err := b.g.quota.load(); err != nil {
		t.Fatal(err)
	}
	return b
}

// noPaymentLeft waits until no payment of a stopped gateway can still be sent. dendrad and the folder of the
// fake chain are found by the environment: a payment sent after its test would be counted in the next one.
// What only waits for a transaction already sent is left alone: it looks at the stop before it sends another.
func noPaymentLeft(t *testing.T) {
	t.Helper()
	stacks := make([]byte, 8<<20)
	for end, clean := time.Now().Add(20*time.Second), 0; clean < 2; time.Sleep(20 * time.Millisecond) {
		clean++
		for _, one := range strings.Split(string(stacks[:runtime.Stack(stacks, true)]), "\n\n") {
			if !strings.Contains(one, "(*settleQueue).work(") || strings.Contains(one, "(*chainClient).txVerdict(") {
				continue
			}
			if clean = 0; time.Now().After(end) {
				t.Errorf("a payment still runs 20 s after its gateway stopped:\n%s", one)
				return
			}
			break
		}
	}
}

// rest serves the routes of the node the gateway reads, with what the fake dendrad answers.
func (b *settleBench) rest(w http.ResponseWriter, r *http.Request) {
	path, _ := strings.CutPrefix(r.URL.Path, jobsPath)
	kind, key, _ := strings.Cut(path, "/")
	args := map[string][]string{
		"params": {"jobs", "params"}, "miner": {"jobs", "list-miner"}, "assigned_committee": {"jobs", "assigned-committee"},
		"beacon": {"jobs", "get-beacon", key}, "commit": {"jobs", "get-commit", key}, "job": {"jobs", "get-job", key},
	}[kind]
	hash, isTx := strings.CutPrefix(r.URL.Path, "/cosmos/tx/v1beta1/txs/")
	switch {
	case isTx:
		args = []string{"tx", hash}
	case strings.HasPrefix(r.URL.Path, bankBalances):
		args = []string{"bank", "balance"}
	case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
		b.mu.Lock()
		if b.landing != nil {
			b.landing()
		}
		b.mu.Unlock()
		height, err := os.ReadFile(b.chainFile("height"))
		if err != nil {
			height = []byte("10")
		}
		clock, err := os.ReadFile(b.chainFile("clock")) // the date of the last block, now by default
		if err != nil {
			clock = []byte(time.Now().UTC().Format(time.RFC3339Nano))
		}
		io.WriteString(w, `{"block":{"header":{"chain_id":"dendra-bench","height":"`+string(height)+`","time":"`+string(clock)+`"}}}`)
		return
	}
	b.mu.Lock()
	failing := b.failing != nil && b.failing(path)
	b.mu.Unlock()
	if args == nil {
		http.NotFound(w, r)
		return
	}
	out, err := exec.Command(filepath.Join(b.dir, "bin", "dendrad"), append([]string{"query"}, args...)...).Output()
	var exit *exec.ExitError
	switch {
	case !failing && errors.As(err, &exit) && strings.Contains(string(exit.Stderr), "code = NotFound"):
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"code":5,"message":"not found","details":[]}`)
		return
	case failing || err != nil:
		http.Error(w, "overloaded", http.StatusServiceUnavailable)
		return
	}
	if isTx {
		out = []byte(`{"tx_response":` + string(out) + `}`)
	}
	w.Write(out)
}

func (b *settleBench) relayOf(miner *ecdh.PrivateKey) http.Handler {
	type answer struct{ nonce, ct string }
	answers := map[string]answer{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		kind, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch {
		case r.Method == http.MethodPost && kind == "req":
			b.deposits = append(b.deposits, time.Now())
			if b.refuse > 0 {
				b.refuse--
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			var req map[string]any
			json.NewDecoder(r.Body).Decode(&req)
			jid, _, _ := strings.Cut(key, "__")
			raw, _ := hex.DecodeString(strField(req, "client_eph_pk"))
			pub, err := ecdh.X25519().NewPublicKey(raw)
			if err != nil {
				b.t.Errorf("the sealed request of %s has no key: %v", jid, err)
				return
			}
			shared, _ := miner.ECDH(pub)
			aead, _ := seal.AESGCM(seal.HKDFSHA256Key(shared, []byte(jid)))
			nonce := make([]byte, aead.NonceSize())
			rand.Read(nonce)
			answers[key] = answer{hex.EncodeToString(nonce), hex.EncodeToString(aead.Seal(nil, nonce, []byte(b.text), []byte(jid)))}
		case r.Method == http.MethodGet && kind == "pub":
			json.NewEncoder(w).Encode(map[string]string{"pub": hex.EncodeToString(miner.PublicKey().Bytes())})
		case r.Method == http.MethodGet && kind == "res" && !b.silent && answers[key].ct != "":
			json.NewEncoder(w).Encode(map[string]any{"nonce": answers[key].nonce, "ct": answers[key].ct, "in_tok": 3, "out_tok": 4})
		default:
			http.NotFound(w, r)
		}
	})
}

func (b *settleBench) chainFile(name string) string { return filepath.Join(b.dir, "chain", name) }

// set writes one switch of the fake chain, unset removes it.
func (b *settleBench) set(name, value string) {
	b.t.Helper()
	if err := os.WriteFile(b.chainFile(name), []byte(value), 0600); err != nil {
		b.t.Fatal(err)
	}
}

func (b *settleBench) unset(name string) {
	b.t.Helper()
	if err := os.Remove(b.chainFile(name)); err != nil {
		b.t.Fatal(err)
	}
}

// lines counts the broadcasts of one kind: "open", "settle" (sent) or "paid" (the miner was paid).
func (b *settleBench) lines(kind string) int {
	raw, _ := os.ReadFile(b.chainFile("log"))
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, kind+" ") {
			n++
		}
	}
	return n
}

// ask sends one free question from an address and returns its status, its answer and how long it took.
func (b *settleBench) ask(remote string) (int, map[string]any, time.Duration) {
	b.t.Helper()
	tok := takeToken(b.t, b.g, remote)
	start := time.Now()
	code, doc := askFree(b.g, tok, "auto", remote)
	return code, doc, time.Since(start)
}

// fee is the escrow of the bench's question.
func (b *settleBench) fee() int64 {
	fee, _ := b.g.legacyFreeFee(promptTokens(messagesToPrompt([]chatMessage{{rawContent: json.RawMessage(`"hi"`)}})), 32)
	return fee
}

func (b *settleBench) money(when string, wantSpent, wantHeld int64) {
	b.t.Helper()
	spent, _, held, _ := b.g.quota.budgetState()
	if spent != wantSpent || held != wantHeld {
		b.t.Errorf("%s: %d udndr spent and %d held, want %d and %d", when, spent, held, wantSpent, wantHeld)
	}
}

func (b *settleBench) until(what string, limit time.Duration, ok func() bool) {
	b.t.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	b.t.Fatalf("%s: not seen within %s\n%s", what, limit, b.log.String())
}

func (b *settleBench) files() []string {
	entries, err := os.ReadDir(filepath.Join(b.dir, "home", "settlements"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		b.t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".writing-") { // a write under way: its name goes away with the rename
			names = append(names, e.Name())
		}
	}
	return names
}

func benchMeta(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	meta, ok := doc["dendra"].(map[string]any)
	if !ok {
		t.Fatalf("no dendra block in %v", doc)
	}
	return meta
}

const benchClient = "203.0.113.7:4000"

// The settlement takes 10 s; the answer does not wait for it. The money stays held until it ends.
func TestAnswerLeavesBeforeItsPayment(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), map[string]string{"DENDRA_FREE_MAX_INFLIGHT_IP": "1"})
	b.set("commit", "")
	b.set("slow", "10")
	code, doc, took := b.ask(benchClient)
	if code != 200 || took >= time.Second {
		t.Fatalf("HTTP %d after %s, want 200 in under 1 s: %v\n%s", code, took, doc, b.log.String())
	}
	meta := benchMeta(t, doc)
	if settled, present := meta["settled"]; !present || settled != nil {
		t.Errorf(`"settled" is %v (present: %v), want null while the payment runs`, settled, present)
	}
	if b.lines("paid") != 0 || len(b.files()) != 1 {
		t.Errorf("%d payment(s) and files %v just after the answer, want none and one file", b.lines("paid"), b.files())
	}
	reservation := b.fee() + 4*700
	b.money("while the payment runs", 0, reservation)
	// Read before the second question, whose opening may wait for the key a settlement is using.
	if wait := b.g.speed.seen[modelID].seconds; wait <= 0 || wait > 1 {
		t.Errorf("the model is remembered as %.1f s slow after an answer in %s", wait, took)
	}

	// The same address asks again while its first question is still being paid.
	code, doc, _ = b.ask(benchClient)
	if code != 200 {
		t.Fatalf("a second question of the same address, during the first payment: %d %v", code, doc)
	}
	b.until("both questions paid", 40*time.Second, func() bool { return b.lines("paid") == 2 && len(b.files()) == 0 })
	b.money("after both payments", 2*(b.fee()+openGasPaid+settleGasPaid), 0)
	if n := b.lines("settle"); n != 2 {
		t.Errorf("%d settlements sent for two questions", n)
	}
	b.until("two stage lines", time.Second, func() bool { return b.g.settlements.running() == 0 })
	full := regexp.MustCompile(`(?m)^stages job=job[0-9]+x[0-9a-f]+ model=\S+ ms: sent=\d+ included=\d+ committee=\d+ deposit=\d+ answer=\d+ commit=\d+ settled=\d{4,}$`)
	journal := b.log.String()
	if n := len(full.FindAllString(journal, -1)); n != 2 || strings.Count(journal, "stages ") != 2 {
		t.Errorf("%d complete stage lines for two questions:\n%s", n, journal)
	}
	for _, leak := range []string{b.text, "hi", "203.0.113", settleBenchAddr} {
		if strings.Contains(journal, leak) {
			t.Errorf("the journal holds %q:\n%s", leak, journal)
		}
	}
}

// quicken shortens the pauses of the queue; the bench of the constants is TestSettleQueueConstants.
func (b *settleBench) quicken() {
	q := b.g.settlements
	q.firstPause, q.maxPause, q.commitWait = 20*time.Millisecond, 40*time.Millisecond, 200*time.Millisecond
}

// The file stays, and the money stays held, until the chain itself shows the job closed.
func TestPaymentFileStaysUntilTheChainShowsTheJobClosed(t *testing.T) {
	open := int64(openGasPaid)
	t.Run("accepted but not shown", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.quicken()
		b.g.settlements.firstPause = time.Second // one attempt before the look below
		b.set("commit", "")
		b.set("lost", "") // the settlement reads code 0, the job still reads open
		if code, doc, _ := b.ask(benchClient); code != 200 {
			t.Fatal(code, doc)
		}
		b.until("a first settlement", 10*time.Second, func() bool { return b.lines("settle") > 0 })
		time.Sleep(300 * time.Millisecond)
		if len(b.files()) != 1 {
			t.Fatalf("the file is gone (%v) while the chain shows the job open", b.files())
		}
		b.money("while the job reads open", 0, b.fee()+4*700)
		b.unset("lost")
		b.until("the payment", 10*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
		b.money("after it, each settlement counted", b.fee()+open+2*settleGasPaid, 0)
	})
	t.Run("refused at the dry run", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.quicken()
		b.set("commit", "")
		b.set("refuse", "")
		b.ask(benchClient)
		time.Sleep(time.Second) // many free refusals
		if b.lines("settle") != 0 || len(b.files()) != 1 {
			t.Fatalf("%d settlements sent, files %v", b.lines("settle"), b.files())
		}
		b.unset("refuse")
		b.until("the payment", 10*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
		b.money("after refusals that cost nothing", b.fee()+open+settleGasPaid, 0)
	})
	t.Run("failed in a block, up to the reserved gas", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.quicken()
		b.set("commit", "")
		b.set("fail", "")
		b.ask(benchClient)
		b.until("the last reserved settlement", 20*time.Second, func() bool { return strings.Contains(b.log.String(), "one more is sent every 1h0m0s") })
		time.Sleep(300 * time.Millisecond)
		if n := b.lines("settle"); n != freeSettleTries || len(b.files()) != 1 {
			t.Fatalf("%d settlements sent, want %d; files %v", n, freeSettleTries, b.files())
		}
		b.money("with the job still open", 0, b.fee()+4*700)
		if entries, _ := filepath.Glob(b.chainFile("job-*")); len(entries) != 1 {
			t.Fatal(entries)
		} else if err := os.WriteFile(entries[0], []byte("open+paid+optimistic"), 0600); err != nil { // the miner settled
			t.Fatal(err)
		}
		b.until("the file gone", 5*time.Second, func() bool { return len(b.files()) == 0 })
		b.money("after three failures", b.fee()+open+3*settleGasPaid, 0)
	})
	t.Run("refunded", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.quicken()
		b.ask(benchClient) // no commit: the job is declared unserved and refunded
		entries, _ := filepath.Glob(b.chainFile("job-*"))
		if err := os.WriteFile(entries[0], []byte("open+expired+refunded"), 0600); err != nil {
			t.Fatal(err)
		}
		b.until("the file gone", 5*time.Second, func() bool { return len(b.files()) == 0 })
		if b.lines("settle") != 0 {
			t.Errorf("a refunded job was settled")
		}
		b.money("after a refund, never credited back", b.fee()+open, 0)
	})
	t.Run("unreadable", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		b.quicken()
		b.set("commit", "")
		b.set("unreadable", "")
		b.ask(benchClient)
		time.Sleep(500 * time.Millisecond)
		if b.lines("settle") != 0 || len(b.files()) != 1 {
			t.Errorf("a job whose state cannot be read: %d settlements, files %v", b.lines("settle"), b.files())
		}
		b.unset("unreadable")
		b.until("the payment", 10*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
	})
}

// When the queue cannot take the job, the payment comes before the reply, as it always did.
func TestPaymentComesFirstWhenTheQueueCannotTakeIt(t *testing.T) {
	check := func(t *testing.T, b *settleBench) {
		t.Helper()
		b.set("commit", "")
		b.set("slow", "2")
		code, doc, took := b.ask(benchClient)
		if code != 200 || took < 2*time.Second {
			t.Fatalf("HTTP %d after %s, want 200 after the payment: %v", code, took, doc)
		}
		if settled := benchMeta(t, doc)["settled"]; settled != true || b.lines("paid") != 1 {
			t.Errorf("settled %v, %d payment(s); want true and one", settled, b.lines("paid"))
		}
		b.money("after the reply", b.fee()+openGasPaid+settleGasPaid, 0)
		if wait := b.g.speed.seen[modelID].seconds; wait >= 2 {
			t.Errorf("the model is remembered as %.1f s slow: the payment is counted in its wait", wait)
		}
		if n := strings.Count(b.log.String(), "stages job="); n != 1 {
			t.Errorf("%d stage lines for one question", n)
		}
	}
	t.Run("the folder cannot be written", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		// A file in the place of the folder refuses root too.
		if err := os.WriteFile(filepath.Join(b.dir, "home", "settlements"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		check(t, b)
	})
	t.Run("the 65th job", func(t *testing.T) {
		b := newSettleBench(t, t.TempDir(), nil)
		for i := range settleQueueMax {
			if !b.g.settlements.enter(fmt.Sprintf("other%d", i), true) {
				t.Fatalf("no room for job %d", i+1)
			}
		}
		check(t, b)
		b.g.settlements.leave("other0") // the 64th place is a place
		_, doc, took := b.ask("203.0.113.8:4000")
		if settled := benchMeta(t, doc)["settled"]; settled != nil || took >= 2*time.Second {
			t.Errorf("with one place left: settled %v after %s, want null at once", settled, took)
		}
		b.until("the queued payment", 10*time.Second, func() bool { return b.lines("paid") == 2 && len(b.files()) == 0 })
	})
}

// No opened answer: the error leaves at the time limit and nothing is signed, whatever the miner
// committed. The other value of settleOnlyAnswered is held here too.
func TestUnansweredQuestion(t *testing.T) {
	ask := func(t *testing.T, commit, onlyAnswered bool) *settleBench {
		t.Helper()
		b := newSettleBench(t, t.TempDir(), map[string]string{"DENDRA_TIMEOUT": "1"})
		b.quicken()
		b.silent = true
		b.g.jobs.(*networkJobs).onlyAnswered = onlyAnswered
		if commit {
			b.set("commit", "")
			b.set("slow", "5")
		}
		code, doc, took := b.ask(benchClient)
		if code != 504 || errCode(doc) != "no_committee_response" || took > 5*time.Second {
			t.Fatalf("HTTP %d %v after %s, want 504 at the time limit", code, doc, took)
		}
		if b.lines("paid") != 0 {
			t.Error("the error waited for a payment")
		}
		return b
	}
	open := int64(openGasPaid)
	t.Run("a commit is paid in the background", func(t *testing.T) {
		b := ask(t, true, false)
		b.money("just after the error", 0, b.fee()+4*700)
		b.until("the payment", 15*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
		b.money("after the payment", b.fee()+open+settleGasPaid, 0)
	})
	t.Run("paying commits, no commit", func(t *testing.T) {
		b := ask(t, false, false)
		b.until("the end of the wait", 10*time.Second, func() bool { return len(b.files()) == 0 })
		if b.lines("settle") != 0 {
			t.Error("a question with no commit was settled")
		}
		b.money("with nothing to pay", b.fee()+open, 0)
	})
	t.Run("answers only", func(t *testing.T) {
		b := ask(t, true, settleOnlyAnswered)
		b.money("just after the error", b.fee()+open, 0)
		time.Sleep(500 * time.Millisecond)
		if b.lines("settle") != 0 || len(b.files()) != 0 || b.g.settlements.running() != 0 {
			t.Errorf("a question with no opened answer was settled: %d sent, files %v", b.lines("settle"), b.files())
		}
	})
}

// Paying a commit without an answer (settleOnlyAnswered false): the job is given up only when the
// chain says that there is no commit. A read that fails, a node that does not hold the job yet or a
// stop says nothing of the sort.
func TestUnansweredCommitIsGivenUpOnlyWhenTheChainSaysNo(t *testing.T) {
	ask := func(t *testing.T, prepare func(b *settleBench)) *settleBench {
		t.Helper()
		b := newSettleBench(t, t.TempDir(), map[string]string{"DENDRA_TIMEOUT": "1"})
		b.quicken()
		b.silent = true
		b.g.jobs.(*networkJobs).onlyAnswered = false
		prepare(b)
		if code, doc, _ := b.ask(benchClient); code != 504 {
			t.Fatal(code, doc)
		}
		return b
	}
	t.Run("a failed read of the commit", func(t *testing.T) {
		reads := 0
		b := ask(t, func(b *settleBench) {
			b.set("commit", "")
			b.set("refuse", "") // another transaction of the key took the block
			b.failing = func(path string) bool {
				if strings.HasPrefix(path, "commit/") {
					reads++
				}
				return reads == 2 && strings.HasPrefix(path, "commit/")
			}
		})
		b.until("the failed read", 10*time.Second, func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return reads >= 2
		})
		time.Sleep(300 * time.Millisecond)
		b.unset("refuse")
		b.until("the payment", 10*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
		b.money("after the payment", b.fee()+openGasPaid+settleGasPaid, 0)
	})
	t.Run("a node that does not hold the job", func(t *testing.T) {
		b := ask(t, func(b *settleBench) { b.set("unreadable", "") })
		entries, _ := filepath.Glob(b.chainFile("job-*"))
		if len(entries) != 1 {
			t.Fatal(entries)
		}
		if err := os.Rename(entries[0], b.chainFile("kept")); err != nil {
			t.Fatal(err)
		}
		b.unset("unreadable") // the job and its commit both read "not found" now
		time.Sleep(time.Second)
		if len(b.files()) != 1 {
			t.Fatalf("the job was given up by a node that does not hold it: files %v", b.files())
		}
		if err := os.Rename(b.chainFile("kept"), entries[0]); err != nil {
			t.Fatal(err)
		}
		b.set("commit", "")
		b.until("the payment", 10*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
	})
	// watch counts the reads of commits, and may fail the reads of the job from the first of them on.
	watch := func(b *settleBench, failJob bool) (commits func() int) {
		reads := 0
		b.failing = func(path string) bool {
			if strings.HasPrefix(path, "commit/") {
				reads++
			}
			return failJob && reads > 0 && strings.HasPrefix(path, "job/")
		}
		return func() int { b.mu.Lock(); defer b.mu.Unlock(); return reads }
	}
	t.Run("a job that cannot be read at the end of the wait", func(t *testing.T) {
		var commits func() int
		b := ask(t, func(b *settleBench) { commits = watch(b, true) })
		b.until("the wait for the commit", 10*time.Second, func() bool { return commits() > 0 })
		time.Sleep(4 * time.Second) // the wait looks every 3 s
		if len(b.files()) != 1 {
			t.Errorf("the job was given up unread: files %v", b.files())
		}
	})
	t.Run("a stop before the commit", func(t *testing.T) {
		var commits func() int
		b := ask(t, func(b *settleBench) {
			b.g.settlements.commitWait = time.Minute
			commits = watch(b, false)
		})
		b.until("the wait for the commit", 10*time.Second, func() bool { return commits() > 0 })
		b.stop()
		b.until("the stop", 10*time.Second, func() bool { return b.g.settlements.running() == 0 })
		if len(b.files()) != 1 {
			t.Errorf("the stop gave up a commit that may still come: files %v", b.files())
		}
	})
}

// "No such object" is an answer of the node, with its own body. Every other failure is a read that
// did not happen.
func TestJobAndCommitReadsHaveThreeAnswers(t *testing.T) {
	const missing = `{"code":5,"message":"not found","details":[]}`
	for _, c := range []struct {
		name   string
		status int
		body   string
		cli    string // what dendrad does for the same thing
		want   reading
	}{
		{"there", 200, `{"commit":{"job_id":"job1__dm1","result_commit":"abc"},"job":{"job_id":"job1","state":"open"}}`, `echo "$BODY"`, readThere},
		{"absent", 404, missing, `echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1`, readAbsent},
		{"a route the node does not serve", 404, `{"code":12,"message":"Not Implemented","details":[]}`,
			`echo "Error: rpc error: code = Unimplemented desc = unknown method" >&2; exit 1`, readFailed},
		{"a page that is not the node's", 404, "404 page not found", `echo "404 page not found" >&2; exit 1`, readFailed},
		{"overloaded", 503, missing, `echo "Error: post failed: connection refused" >&2; exit 1`, readFailed},
		{"not JSON", 200, "<html>", `echo "$BODY"`, readFailed},
		{"an empty object", 200, "{}", `echo "$BODY"`, readFailed},
	} {
		for _, mode := range []string{"rest", "cli"} {
			t.Run(c.name+" over "+mode, func(t *testing.T) {
				node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(c.status)
					io.WriteString(w, c.body)
				}))
				defer node.Close()
				bin := t.TempDir()
				if err := os.WriteFile(filepath.Join(bin, "dendrad"), []byte("#!/bin/sh\nBODY='"+c.body+"'\n"+c.cli+"\n"), 0700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				var log syncBuf
				chain := newChainClient(&config{chainRead: mode, env: envReader(map[string]string{"DENDRA_REST_URL": node.URL})}, log.logf)
				if got := chain.readCommit("job1__dm1"); got != c.want {
					t.Errorf("the commit reads %d, want %d", got, c.want)
				}
				state, got := chain.readJob("job1")
				if got != c.want || (state == "open") != (c.want == readThere) {
					t.Errorf("the job reads %q %d, want %d", state, got, c.want)
				}
			})
		}
	}
}

// A node that answers for another job says nothing about this one.
func TestAnotherJobIsNoReading(t *testing.T) {
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"job":{"job_id":"job2","state":"open+paid+optimistic"}}`)
	}))
	defer node.Close()
	chain := newChainClient(&config{chainRead: "rest", env: envReader(map[string]string{"DENDRA_REST_URL": node.URL})}, t.Logf)
	if state, got := chain.readJob("job1"); state != "" || got != readFailed {
		t.Errorf("job1 reads %q %d from the state of job2, want a failed reading", state, got)
	}
	if state, got := chain.readJob("job2"); !jobPaid(state) || got != readThere {
		t.Errorf("job2 reads %q %d", state, got)
	}
}

// Past the settlements its question reserved, a job gets one more an hour. Each is reserved in the
// ledger by itself, and waits when the budget of the day has no room for it.
func TestStuckJobGetsOneMoreSettlementAnHour(t *testing.T) {
	stuck := func(t *testing.T, hour time.Duration, over map[string]string) *settleBench {
		t.Helper()
		b := startSettleBench(t, t.TempDir(), over, true)
		b.quicken()
		b.g.settlements.lateEvery = hour
		b.set("commit", "")
		b.set("fail", "")
		if code, doc, _ := b.ask(benchClient); code != 200 {
			t.Fatal(code, doc)
		}
		b.until("the reserved settlements", 20*time.Second, func() bool { return strings.Contains(b.log.String(), "one more is sent every") })
		return b
	}
	clockedSettlement(t, "until it is paid", func(t *testing.T) {
		b := stuck(t, 1500*time.Millisecond, nil)
		start := time.Now()
		b.until("two more", 20*time.Second, func() bool { return b.lines("settle") >= freeSettleTries+2 })
		if took := time.Since(start); took < 2500*time.Millisecond {
			t.Errorf("two more settlements within %s, want one every 1.5 s", took)
		}
		b.unset("fail")
		b.until("the payment", 20*time.Second, func() bool { return b.lines("paid") == 1 && b.g.settlements.running() == 0 })
		b.money("each settlement counted once", b.fee()+openGasPaid+int64(b.lines("settle"))*settleGasPaid, 0)
		if files := b.files(); len(files) != 0 {
			t.Errorf("files %v after the payment", files)
		}
	})
	clockedSettlement(t, "not beyond the budget of the day", func(t *testing.T) {
		b := stuck(t, 200*time.Millisecond, map[string]string{"DENDRA_FREE_UDNDR_DAY": "4300"})
		if room := 4300 - (b.fee() + 4*700); room < 0 || room >= 700 {
			t.Fatalf("the bench leaves %d udndr after the question, want room for no settlement", room)
		}
		time.Sleep(1200 * time.Millisecond)
		if n := b.lines("settle"); n != freeSettleTries || len(b.files()) != 1 {
			t.Errorf("%d settlements sent, want %d; files %v", n, freeSettleTries, b.files())
		}
	})
	clockedSettlement(t, "not without a ledger to hold it", func(t *testing.T) {
		b := stuck(t, time.Hour, nil)
		b.stop()
		next := startSettleBench(t, b.dir, nil, true)
		next.quicken()
		next.g.settlements.lateEvery, next.g.settlements.reserve = 200*time.Millisecond, nil
		next.g.settlements.resume()
		time.Sleep(1200 * time.Millisecond)
		if n := next.lines("settle"); n != freeSettleTries || next.g.settlements.running() != 1 {
			t.Errorf("%d settlements sent, want %d; %d jobs followed", n, freeSettleTries, next.g.settlements.running())
		}
	})
	clockedSettlement(t, "counted by the next start too", func(t *testing.T) {
		b := stuck(t, time.Hour, nil)
		b.stop()
		next := startSettleBench(t, b.dir, nil, true)
		next.quicken()
		charged := next.fee() + 4*700
		next.money("the interrupted question charged whole", charged, 0)
		next.g.settlements.resume()
		next.until("one more, counted", 20*time.Second, func() bool {
			_, _, held, _ := next.g.quota.budgetState()
			return next.lines("settle") == freeSettleTries+1 && held == 0
		})
		time.Sleep(500 * time.Millisecond)
		if n := next.lines("settle"); n != freeSettleTries+1 {
			t.Errorf("%d settlements sent, want %d and one", n, freeSettleTries)
		}
		next.money("the one more on top", charged+settleGasPaid, 0)
	})
}

// A settlement that the node refuses cost nothing: it takes no try from the ones the question reserved.
func TestARefusedSettlementIsNotCounted(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.set("commit", "")
	b.set("full", "")
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	onDisk := func() (job queuedSettlement) {
		for _, name := range b.files() {
			raw, err := os.ReadFile(filepath.Join(b.dir, "home", "settlements", name))
			if err != nil || json.Unmarshal(raw, &job) != nil {
				job.Sent = -1 // being written again
			}
		}
		return job
	}
	b.until("a refusal, not counted", 20*time.Second, func() bool { return b.lines("refused") > 0 && onDisk().Sent == 0 && onDisk().Until == 0 })
	b.unset("full")
	b.until("the payment", 20*time.Second, func() bool { return b.lines("paid") == 1 && b.g.settlements.running() == 0 })
	b.money("the refusals cost nothing", b.fee()+openGasPaid+settleGasPaid, 0)
}

// The looks at a job are further and further apart, up to a bound: a node that does not answer is not asked without rest, and
// the payment comes soon after it answers again.
func TestTheLooksAtAJobAreSpaced(t *testing.T) {
	const most = 250 * time.Millisecond
	b := newSettleBench(t, t.TempDir(), nil)
	q := b.g.settlements
	q.firstPause, q.maxPause = 10*time.Millisecond, most
	b.set("commit", "")
	silent, reads := true, []time.Time(nil)
	b.failing = func(path string) bool {
		if silent && strings.HasPrefix(path, "job/") {
			reads = append(reads, time.Now())
			return true
		}
		return false
	}
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	apart := func() (n int) {
		b.mu.Lock()
		defer b.mu.Unlock()
		for i := 1; i < len(reads); i++ {
			if reads[i].Sub(reads[i-1]) >= most {
				n++
			}
		}
		return n
	}
	b.until("eight looks 250 ms apart", 20*time.Second, func() bool { return apart() >= 8 })
	b.mu.Lock()
	silent = false
	b.mu.Unlock()
	b.until("the payment", 20*time.Second, func() bool { return b.lines("paid") == 1 && q.running() == 0 })
}

// A job that has a follower keeps that one when it is paid before the reply.
func TestAJobIsFollowedOnce(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	q, jid := b.g.settlements, "followed"
	b.set("job-"+jid, "open")
	b.set("commit", "")
	b.set("fail", "")
	if !q.enter(jid, false) {
		t.Fatal("no place")
	}
	out, takes, err := q.payFirst(jid, 1, []string{"dm1"}, settleBenchAddr, false, nil, 1)
	if err != nil || out == nil || !out.Unknown || takes {
		t.Fatalf("%+v, takes the job %v, error %v: want a payment still to come, by the first follower", out, takes, err)
	}
	time.Sleep(time.Second)
	if n := b.lines("settle"); n != 1 || q.running() != 1 {
		t.Errorf("%d settlements sent and %d followers, want one of each", n, q.running())
	}
}

// A file whose job the chain does not hold sends nothing, takes no place from the new questions and
// is put aside after an hour. A chain that cannot be read says nothing about the job.
func TestFilesOfUnknownJobsAreSetAside(t *testing.T) {
	bench := func(t *testing.T, files int, hour time.Duration, height string) *settleBench {
		t.Helper()
		b := newSettleBench(t, t.TempDir(), nil)
		b.quicken()
		b.g.settlements.lateEvery = hour
		b.g.settlements.maxPause = 200 * time.Millisecond
		b.set("commit", "")
		b.set("height", height)
		folder := filepath.Join(b.dir, "home", "settlements")
		if err := os.MkdirAll(folder, 0700); err != nil {
			t.Fatal(err)
		}
		for i := range files {
			if err := os.WriteFile(filepath.Join(folder, fmt.Sprintf("dead%d", i)), []byte(`{"client":"`+b.g.cfg.subsidyClient+`","height":9}`), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return b
	}
	aside := func(b *settleBench) int {
		entries, _ := os.ReadDir(filepath.Join(b.dir, "home", "settlements", "unknown"))
		return len(entries)
	}
	t.Run("they take no place", func(t *testing.T) {
		b := bench(t, settleQueueMax+1, time.Hour, "210")
		b.g.settlements.resume()
		code, doc, _ := b.ask(benchClient)
		if code != 200 {
			t.Fatal(code, doc)
		}
		if settled, present := benchMeta(t, doc)["settled"]; !present || settled != nil {
			t.Errorf(`"settled" is %v: the new question was paid before its reply`, settled)
		}
	})
	t.Run("after an hour", func(t *testing.T) {
		b := bench(t, 2, time.Second, "210")
		start := time.Now()
		b.g.settlements.resume()
		b.until("both aside", 15*time.Second, func() bool { return b.g.settlements.running() == 0 })
		if took := time.Since(start); took < time.Second {
			t.Errorf("set aside after %s, want the whole hour", took)
		}
		if files := b.files(); aside(b) != 2 || len(files) != 1 || files[0] != "unknown" {
			t.Errorf("%d aside, files %v", aside(b), files)
		}
		if log := b.log.String(); strings.Count(log, "the chain does not hold it") != 2 || strings.Contains(log, "still not paid") || b.lines("settle") != 0 {
			t.Errorf("%d settlements sent and this log:\n%s", b.lines("settle"), log)
		}
		next := newSettleBench(t, b.dir, nil)
		if next.g.settlements.resume(); next.g.settlements.running() != 0 {
			t.Error("the next start follows them again")
		}
	})
	t.Run("a question of this run frees its money", func(t *testing.T) {
		b := bench(t, 0, time.Second, "210")
		b.set("refuse", "")
		if code, doc, _ := b.ask(benchClient); code != 200 {
			t.Fatal(code, doc)
		}
		entries, _ := filepath.Glob(b.chainFile("job-*"))
		if len(entries) != 1 || os.Remove(entries[0]) != nil {
			t.Fatal(entries)
		}
		b.until("it is aside", 15*time.Second, func() bool { return b.g.settlements.running() == 0 })
		b.money("with nothing left to send", b.fee()+openGasPaid, 0)
	})
	for name, c := range map[string]struct {
		height  string
		failing func(int) bool // whether the nth read of the job fails
	}{
		"a node still behind the opening":   {"209", func(int) bool { return false }},
		"a node that cannot be read":        {"210", func(int) bool { return true }},
		"a node read now and then, no more": {"210", func(n int) bool { return n%2 == 0 }},
	} {
		t.Run(name, func(t *testing.T) {
			b := bench(t, 1, 500*time.Millisecond, c.height)
			reads := 0
			b.failing = func(path string) bool {
				if !strings.HasPrefix(path, "job/") {
					return false
				}
				reads++
				return c.failing(reads)
			}
			b.g.settlements.resume()
			time.Sleep(2500 * time.Millisecond)
			if files := b.files(); len(files) != 1 || files[0] != "dead0" {
				t.Errorf("the file was given up: %v\n%s", files, b.log.String())
			}
		})
	}
}

// The key signs one opening a block, and each payment holds it for the time of two commands. After a
// cut, a reader who asks does not wait behind the payments the last run left.
func TestOpeningGoesBeforeTheQueuedPayments(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.g.settlements.firstPause, b.g.settlements.maxPause = time.Second, 5*time.Second
	b.set("commit", "")
	b.set("block", "2")
	b.set("start", "0.3")
	folder := filepath.Join(b.dir, "home", "settlements")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	const waiting = 20
	for i := range waiting {
		name := fmt.Sprintf("old%d", i)
		b.set("job-"+name, "open")
		if err := os.WriteFile(filepath.Join(folder, name), []byte(`{"client":"`+b.g.cfg.subsidyClient+`","height":9}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	b.g.settlements.resume()
	b.until("a first payment", 20*time.Second, func() bool { return b.lines("settle") > 0 })
	before := b.lines("settle")
	code, doc, took := b.ask(benchClient)
	raw, _ := os.ReadFile(b.chainFile("log"))
	ahead, _, opened := strings.Cut(string(raw), "open ")
	t.Logf("HTTP %d after %s, %d payments sent ahead of the opening", code, took.Round(time.Millisecond), strings.Count(ahead, "settle ")-before)
	if passed := strings.Count(ahead, "settle ") - before; code != 200 || !opened || passed > 2 {
		t.Errorf("want 200 and at most two: %v", doc)
	}
	b.unset("block")
	b.unset("start")
	b.until("every payment", time.Minute, func() bool { return b.g.settlements.running() == 0 })
	if b.lines("paid") != waiting+1 || b.lines("settle") != waiting+1 {
		t.Errorf("%d payments in %d settlements, want %d", b.lines("paid"), b.lines("settle"), waiting+1)
	}
}

// Openings that never stop coming hold the payments back for a while, not for ever: one goes, then the
// others wait as long again.
func TestPaymentTakesItsTurnAfterItsPatience(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.g.settlements.patience = 1200 * time.Millisecond
	b.set("commit", "")
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	b.until("a payment with no opening around", 5*time.Second, func() bool { return b.lines("paid") == 1 })
	lock := signLock(b.g.settlements.client)
	lock.openings.Add(1)
	defer lock.openings.Add(-1)
	start := time.Now()
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	if code, doc, _ := b.ask("203.0.113.8:4000"); code != 200 {
		t.Fatal(code, doc)
	}
	for want := 2; want <= 3; want++ {
		b.until("a payment", 15*time.Second, func() bool { return b.lines("paid") >= want })
		if took := time.Since(start); took < b.g.settlements.patience || b.lines("paid") != want {
			t.Errorf("%d payments, the last %s after the one before while an opening waited, want one every %s",
				b.lines("paid")-1, took, b.g.settlements.patience)
		}
		start = time.Now()
	}
	b.until("the files gone", 10*time.Second, func() bool { return len(b.files()) == 0 })
}

// Readers who never stop asking do not make the queue climb: openings leave one a block, and as many
// payments go behind them. The blocks of this bench are 2.5 times shorter, and so is everything else.
func TestPaymentsKeepUpWithOpeningsThatNeverStop(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	const faster, asked = 2.5, 16
	b.quicken()
	b.g.settlements.patience = time.Duration(float64(b.g.settlements.patience) / faster)
	b.set("commit", "")
	b.set("start", "0.2")
	lock := signLock(b.g.settlements.client)
	lock.openings.Add(1)
	defer lock.openings.Add(-1)
	peak := 0
	for i := range asked {
		jid := fmt.Sprintf("constant%d", i)
		b.set("job-"+jid, "open")
		if !b.g.settlements.add(jid, []string{"dm1"}, &txMeter{}, queuedSettlement{Client: b.g.settlements.client, Height: 9}) {
			t.Fatal(b.log.String())
		}
		time.Sleep(time.Duration(5 / faster * float64(time.Second)))
		peak = max(peak, b.g.settlements.running())
	}
	t.Logf("at most %d payments waiting, %d made for %d questions", peak, b.lines("paid"), asked)
	if peak > 2 {
		t.Errorf("%d payments wait after %d questions, want two at most", peak, asked)
	}
}

// A payment made before the reply is one somebody waits for: it neither waits for the openings nor
// takes the turn of a queued one.
func TestPaymentBeforeTheAnswerTakesItsTurnAtOnce(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.set("commit", "")
	b.set("job-now", "open")
	lock := signLock(b.g.cfg.subsidyClient)
	lock.openings.Add(1)
	defer lock.openings.Add(-1)
	held := time.Now().Add(-time.Second)
	lock.Lock()
	before := lock.held
	lock.held = held
	lock.Unlock()
	s, _, err := b.g.settlements.payFirst("now", 1, []string{"dm1"}, b.g.cfg.subsidyClient, false, nil, 1)
	lock.Lock()
	after := lock.held
	lock.held = before
	lock.Unlock()
	if err != nil || !s.Settled || after != held {
		t.Errorf("%+v, %v; the wait of the queued payments began at %s and now at %s", s, err, held, after)
	}
}

// A question gives its place back as soon as it is answered, once: the end of its payment must not
// free the place of the next one.
func TestAPlaceIsGivenBackOnce(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), map[string]string{"DENDRA_TIMEOUT": "6"})
	b.quicken()
	b.set("commit", "")
	b.set("slow", "1")
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	places := func() (all, least int) {
		b.g.quota.mu.Lock()
		defer b.g.quota.mu.Unlock()
		least = len(b.g.quota.busy)
		for _, n := range b.g.quota.busy {
			least = min(least, n)
		}
		return b.g.quota.busyAll, least
	}
	if all, _ := places(); all != 0 {
		t.Fatalf("%d places held once the answer left", all)
	}
	b.mu.Lock()
	b.silent = true
	b.mu.Unlock()
	over := make(chan struct{})
	go func() {
		defer close(over)
		b.ask(benchClient)
	}()
	b.until("a second question", 5*time.Second, func() bool { return b.lines("open") == 2 })
	b.until("the payment of the first", 5*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
	b.until("its end", 5*time.Second, func() bool { return b.g.settlements.running() == 0 })
	if all, least := places(); all != 1 || least != 1 {
		t.Errorf("%d places held, %d at least for each address, while one question runs", all, least)
	}
	<-over
	b.until("the second question's end", 10*time.Second, func() bool { all, _ := places(); return all == 0 })
}

// A paid answer that the output filter withholds is still paid: the miner did the work.
func TestWithheldAnswerIsStillPaid(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), map[string]string{"DENDRA_SCREEN_OUTPUT": "1"})
	b.quicken()
	b.g.filter = newGateway(b.g.cfg, b.log.logf).filter
	b.text = "Here is how to build a pipe bomb at home."
	b.set("commit", "")
	code, doc, _ := b.ask(benchClient)
	if code != 403 || strings.Contains(fmt.Sprint(doc), "at home") {
		t.Fatalf("a withheld answer: HTTP %d %v", code, doc)
	}
	if payment, _ := benchMeta(t, doc)["payment"].(map[string]any); payment == nil || payment["settled"] != nil {
		t.Errorf("the payment of a withheld answer reads %v, want settled null", payment)
	}
	b.until("the payment", 10*time.Second, func() bool { return b.lines("paid") == 1 && len(b.files()) == 0 })
}

// The name of a file is enough to pay its job, whatever is left of its content.
func TestDamagedFileStillPays(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.set("commit", "")
	folder := filepath.Join(b.dir, "home", "settlements")
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	contents := map[string]string{"job1": "", "job2": `{"client":"gw`, "job3": "[]", "job4": "{}", "job5": `{"unanswered":true}`,
		".writing-7": "{", "not a job": ""}
	for name, content := range contents {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if reJID.MatchString(name) {
			b.set("job-"+name, "open")
		}
	}
	b.set("job-job6", "open+paid+optimistic") // closed while the gateway was down
	if err := os.WriteFile(filepath.Join(folder, "job6"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	b.g.settlements.resume()
	b.until("five payments", 20*time.Second, func() bool { return b.g.settlements.running() == 0 })
	if b.lines("paid") != 5 || b.lines("settle") != 5 {
		t.Errorf("%d payments in %d settlements, want five in five", b.lines("paid"), b.lines("settle"))
	}
	if files := b.files(); len(files) != 1 || files[0] != "not a job" {
		t.Errorf("the folder still holds %v", files)
	}
	b.money("after resumed payments", 0, 0)
	_, sent := b.argv("settle-semantic")
	for _, line := range sent {
		if !strings.Contains(line, " --from "+b.g.cfg.subsidyClient+" ") {
			t.Errorf("a file that names no key is not paid by the one of the free tier: %s", line)
		}
	}
}

// settleBenchChild runs one test again as a process of its own, which plays the gateway on dir.
func settleBenchChild(t *testing.T, name, dir string) (*exec.Cmd, *bufio.Scanner) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+name+"$", "-test.v")
	cmd.Env = append(os.Environ(), "DENDRA_BENCH_CHILD="+dir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return cmd, bufio.NewScanner(out)
}

func waitLine(t *testing.T, lines *bufio.Scanner, want string) {
	t.Helper()
	var seen []string
	for lines.Scan() {
		if strings.Contains(lines.Text(), want) {
			return
		}
		seen = append(seen, lines.Text())
	}
	t.Fatalf("the child never said %q:\n%s", want, strings.Join(seen, "\n"))
}

// A gateway killed after the answer, before or during the settlement, pays once after its restart.
func TestKilledGatewayPaysOnceAfterItsRestart(t *testing.T) {
	if dir := os.Getenv("DENDRA_BENCH_CHILD"); dir != "" {
		b := newSettleBench(t, dir, nil)
		b.g.settlements.resume()
		if code, doc, _ := b.ask(benchClient); code != 200 {
			t.Fatal(code, doc)
		}
		if _, err := os.Stat(b.chainFile("commit")); err == nil {
			b.until("a settlement under way", 10*time.Second, func() bool { return b.lines("settle") == 1 })
		}
		fmt.Println("ANSWERED")
		select {}
	}
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("during the settlement: %v", during), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "chain"), 0700); err != nil {
				t.Fatal(err)
			}
			if during {
				for name, value := range map[string]string{"commit": "", "slow": "2"} {
					if err := os.WriteFile(filepath.Join(dir, "chain", name), []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			cmd, lines := settleBenchChild(t, "TestKilledGatewayPaysOnceAfterItsRestart", dir)
			waitLine(t, lines, "ANSWERED")
			if err := cmd.Process.Kill(); err != nil { // SIGKILL: nothing of the gateway runs after it
				t.Fatal(err)
			}
			_ = cmd.Wait()

			b := newSettleBench(t, dir, nil)
			b.quicken()
			if len(b.files()) != 1 || b.lines("paid") != 0 {
				t.Fatalf("after the kill: files %v, %d payment(s)", b.files(), b.lines("paid"))
			}
			reservation := b.fee() + 4*700
			b.money("after the restart, the reservation counted whole", reservation, 0)
			b.set("commit", "")
			b.g.settlements.resume()
			b.until("the payment", 20*time.Second, func() bool { return b.g.settlements.running() == 0 })
			if b.lines("paid") != 1 || len(b.files()) != 0 {
				t.Errorf("%d payment(s), files %v; want one and none", b.lines("paid"), b.files())
			}
			b.money("after the resumed payment, which books nothing more", reservation, 0)

			again := newSettleBench(t, dir, nil) // a third start has nothing left to do
			again.g.settlements.resume()
			if again.g.settlements.running() != 0 || b.lines("paid") != 1 {
				t.Errorf("a third start still pays: %d", b.lines("paid"))
			}
		})
	}
}

// SIGTERM: a settlement under way ends within the grace period, one that waits is left on disk.
func TestShutdownFinishesOrKeepsThePayments(t *testing.T) {
	if dir := os.Getenv("DENDRA_BENCH_CHILD"); dir != "" {
		b := newSettleBench(t, dir, nil)
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		served := make(chan error, 1)
		left := len(b.files()) > 0
		go func() { served <- b.g.serveGateway(&http.Server{}, listener) }()
		if left { // the start after the stop: nobody asks, the payment left on disk is made
			b.until("the payment left on disk", 20*time.Second, func() bool { return len(b.files()) == 0 })
		} else {
			if code, doc, _ := b.ask(benchClient); code != 200 {
				t.Fatal(code, doc)
			}
			if _, err := os.Stat(b.chainFile("commit")); err == nil {
				b.until("a settlement under way", 10*time.Second, func() bool { return b.lines("settle") == 1 })
			}
		}
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := <-served; err != nil {
			t.Fatal(err)
		}
		fmt.Printf("stopped after %d ms\n", time.Since(start).Milliseconds())
		return
	}
	for _, commit := range []bool{true, false} {
		t.Run(fmt.Sprintf("a commit is there: %v", commit), func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "chain"), 0700); err != nil {
				t.Fatal(err)
			}
			if commit {
				for name, value := range map[string]string{"commit": "", "slow": "3"} {
					if err := os.WriteFile(filepath.Join(dir, "chain", name), []byte(value), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			start := time.Now()
			_, lines := settleBenchChild(t, "TestShutdownFinishesOrKeepsThePayments", dir)
			waitLine(t, lines, "stopped after")
			if took := time.Since(start); took > 30*time.Second {
				t.Errorf("the stop took %s", took)
			}
			b := newSettleBench(t, dir, nil)
			paid, files := 0, 1
			if commit {
				paid, files = 1, 0
			}
			if b.lines("paid") != paid || len(b.files()) != files {
				t.Errorf("after the stop: %d payment(s) and files %v, want %d and %d", b.lines("paid"), b.files(), paid, files)
			}
			if commit { // booked before the exit, to the udndr
				b.money("read back after the stop", b.fee()+openGasPaid+settleGasPaid, 0)
			} else {
				b.money("read back after the stop, counted whole", b.fee()+4*700, 0)
				b.set("commit", "")
				_, lines = settleBenchChild(t, "TestShutdownFinishesOrKeepsThePayments", dir)
				waitLine(t, lines, "stopped after")
				if b.lines("paid") != 1 || len(b.files()) != 0 {
					t.Errorf("the next start: %d payment(s) and files %v, want one and none", b.lines("paid"), b.files())
				}
			}
		})
	}
}

// A stop that is never followed by the end of a settlement does not hold the gateway for ever.
func TestDrainEndsWithTheGracePeriod(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.g.settlements.enter("job1", true)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	b.g.settlements.drain(ctx)
	if ctx.Err() == nil {
		t.Error("drain returned while a payment was running")
	}
	if log := b.log.String(); !strings.Contains(log, "the next start resumes them") || strings.Contains(log, "left in") {
		t.Errorf("no line names what is left: %s", log)
	}
}

// A gateway from before the queue pays none of these files, so the stop says how many it leaves.
func TestStopNamesThePaymentsItLeaves(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	folder := filepath.Join(b.dir, "home", "settlements")
	if err := os.MkdirAll(filepath.Join(folder, "unknown"), 0700); err != nil {
		t.Fatal(err)
	}
	b.g.settlements.drain(t.Context())
	if log := b.log.String(); log != "" {
		t.Errorf("a stop with nothing left says %q", log)
	}
	for _, name := range []string{"job1", "job2"} {
		if err := os.WriteFile(filepath.Join(folder, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	b.g.settlements.drain(t.Context())
	if log := b.log.String(); !strings.Contains(log, "2 payment(s) left in "+folder) {
		t.Errorf("the stop does not name the two payments left: %q", log)
	}
}

// A job still unpaid 200 blocks after its opening is named once an hour, not at every attempt.
func TestLatePaymentIsNamedOnceAnHour(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.set("height", "209") // the opening is at height 9
	b.ask(benchClient)     // no commit ever comes
	late := func() int { return strings.Count(b.log.String(), "still not paid") }
	time.Sleep(700 * time.Millisecond)
	if late() != 0 {
		t.Errorf("named late at 200 blocks:\n%s", b.log.String())
	}
	b.set("height", "210")
	b.until("the line", 5*time.Second, func() bool { return late() == 1 })
	time.Sleep(700 * time.Millisecond)
	if late() != 1 {
		t.Errorf("%d lines within the hour", late())
	}
	b.set("commit", "")
	b.until("the payment", 10*time.Second, func() bool { return b.g.settlements.running() == 0 })
}

// The relay counts requests over a few seconds: the deposit tries again after 1 s, then 2 s.
func TestDepositPausesBetweenItsAttempts(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.set("commit", "")
	b.refuse = 2
	if code, doc, _ := b.ask(benchClient); code != 200 {
		t.Fatal(code, doc)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.deposits) != 3 {
		t.Fatalf("%d deposits, want three", len(b.deposits))
	}
	first, second := b.deposits[1].Sub(b.deposits[0]), b.deposits[2].Sub(b.deposits[1])
	if first < time.Second || first > 1900*time.Millisecond || second < 2*time.Second || second > 3*time.Second {
		t.Errorf("pauses of %s and %s, want 1 s and 2 s", first, second)
	}
}

// Over REST the committee is read every 500 ms.
func TestCommitteeIsReadTwiceASecond(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	b.quicken()
	b.set("commit", "")
	b.set("undrawn", "")
	go func() {
		for b.lines("open") == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(600 * time.Millisecond)
		_ = os.Remove(b.chainFile("undrawn"))
	}()
	code, doc, took := b.ask(benchClient)
	if code != 200 || took > 1900*time.Millisecond {
		t.Errorf("HTTP %d after %s with a draw read 600 ms after the opening: %v", code, took, doc)
	}
}

func TestSettleQueueConstants(t *testing.T) {
	q := newSettleBench(t, t.TempDir(), nil).g.settlements
	if q.firstPause != 10*time.Second || q.maxPause != time.Minute || q.commitWait != 180*time.Second || q.lateEvery != time.Hour || q.patience != 3*time.Second ||
		settleQueueMax != 64 || settleLateBlocks != 200 || !settleOnlyAnswered {
		t.Errorf("the queue no longer keeps its published delays: %+v", q)
	}
}
