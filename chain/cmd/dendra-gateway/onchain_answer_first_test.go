package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

// TestAnswerFirstOnChain: the settlement queue against a real chain, over HTTP and REST as on the
// host. It is driven by dendra/onchain-staging/dendra_answer_first_disposable_test.sh, which starts
// a chain with one registered miner; without DENDRA_ANSWER_FIRST_NODE it is skipped.
//
// The miner's commit is sent only when a case says so, several seconds after its answer: an answer
// that is shown while the chain holds no commit cannot have waited for a payment. Every case sets
// the debit of the paying key beside the ledger, and the miner's income beside the one of a
// question settled before its answer.
func TestAnswerFirstOnChain(t *testing.T) {
	if os.Getenv("DENDRA_ANSWER_FIRST_NODE") == "" {
		t.Skip("no node: run dendra/onchain-staging/dendra_answer_first_disposable_test.sh")
	}
	c := newFirstChain(t)
	reference := int64(0)
	same := func(t *testing.T, income int64) {
		t.Helper()
		if income <= 0 || reference != 0 && income != reference {
			t.Errorf("the miner received %d udndr, want %d", income, reference)
		}
		reference = income
	}

	t.Run("the answer first, the payment after", func(t *testing.T) {
		if marked, _ := c.serviceMark(t); marked {
			t.Fatal("the miner carries a service mark before any question")
		}
		c.untilFinal(t, func(home string) int64 {
			b := c.gateway(t, home, nil)
			meta, took := c.askAnswered(t, b)
			if settled, present := meta["settled"]; !present || settled != nil {
				t.Errorf(`"settled" is %v (present: %v), want null`, settled, present)
			}
			if c.committed() || len(b.files()) != 1 || c.state(b) != "open" {
				t.Errorf("at the answer: a commit is there: %v, files %v, state %q", c.committed(), b.files(), c.state(b))
			}
			b.money("while the payment waits", 0, c.reservation(b))
			b.until("the payment", 60*time.Second, func() bool { return b.g.settlements.running() == 0 })
			if state := c.state(b); !jobPaid(state) || len(b.files()) != 0 {
				t.Errorf("after the queue: state %q, files %v", state, b.files())
			}
			c.debitIsCounted(t, b)
			t.Logf("answered in %s, paid %s after the question", took.Round(time.Millisecond), time.Since(c.asked).Round(time.Millisecond))
			income := c.income(b)
			if income > 0 {
				same(t, income)
			}
			return income
		})
		if marked, kept := c.serviceMark(t); kept && !marked {
			t.Error("the miner was paid and carries no service mark: the client did not sign the settlement")
		} else {
			t.Logf("service mark: %v (kept by this chain: %v)", marked, kept)
		}
	})

	t.Run("the payment first, as when the queue is full", func(t *testing.T) {
		c.untilFinal(t, func(home string) int64 {
			b := c.gateway(t, home, nil)
			b.g.jobs.(*networkJobs).settlements = nil
			meta, took := c.askAnswered(t, b)
			if meta["settled"] != true || !c.committed() {
				t.Errorf(`"settled" is %v, want true`, meta["settled"])
			}
			c.debitIsCounted(t, b)
			t.Logf("answered in %s", took.Round(time.Millisecond))
			income := c.income(b)
			if income > 0 {
				same(t, income)
			}
			return income
		})
	})

	t.Run("a gateway stopped before the payment", func(t *testing.T) {
		c.untilFinal(t, func(home string) int64 {
			b := c.gateway(t, home, nil)
			stopping, stop := context.WithCancel(context.Background())
			b.g.jobs.(*networkJobs).chain.stopping = stopping
			c.askAnswered(t, b)
			stop()
			b.until("the stop", 10*time.Second, func() bool { return b.g.settlements.running() == 0 })
			if len(b.files()) != 1 {
				t.Fatalf("after the stop: files %v, want one", b.files())
			}
			next := c.gateway(t, home, nil)
			next.g.settlements.resume()
			next.until("the payment", 60*time.Second, func() bool { return next.g.settlements.running() == 0 })
			if state := c.state(next); !jobPaid(state) || len(next.files()) != 0 {
				t.Errorf("after the restart: state %q, files %v", state, next.files())
			}
			next.money("the reservation counted whole, once", c.reservation(next), 0)
			if debit := c.before - c.balance(t, c.client); debit <= 0 || debit > c.reservation(next) {
				t.Errorf("the paying key was debited %d udndr for %d counted", debit, c.reservation(next))
			}
			income := c.income(next)
			if income > 0 {
				same(t, income)
			}
			return income
		})
	})

	t.Run("no answer, paying commits: the commit is paid", func(t *testing.T) {
		c.untilFinal(t, func(home string) int64 {
			b := c.gateway(t, home, map[string]string{"DENDRA_TIMEOUT": "4"})
			b.silent, b.g.jobs.(*networkJobs).onlyAnswered = true, false
			if code, doc, took := c.ask(b); code != 504 || took > 30*time.Second {
				t.Fatalf("HTTP %d after %s, want 504: %v\n%s", code, took, doc, b.log.String())
			}
			b.until("the payment", 60*time.Second, func() bool { return b.g.settlements.running() == 0 })
			if state := c.state(b); !jobPaid(state) {
				t.Errorf("state %q, want a paid job", state)
			}
			c.debitIsCounted(t, b)
			income := c.income(b)
			if income > 0 {
				same(t, income)
			}
			return income
		})
	})

	t.Run("no answer, answers only: nothing is signed", func(t *testing.T) {
		b := c.gateway(t, t.TempDir(), map[string]string{"DENDRA_TIMEOUT": "4"})
		b.silent = true
		if code, doc, _ := c.ask(b); code != 504 {
			t.Fatalf("HTTP %d, want 504: %v\n%s", code, doc, b.log.String())
		}
		b.until("the commit", 30*time.Second, c.committed)
		time.Sleep(5 * time.Second) // a settlement, if one were signed, would be in a block by now
		if state := c.state(b); state != "open" || len(b.files()) != 0 {
			t.Errorf("state %q and files %v, want an open job and none", state, b.files())
		}
		c.debitIsCounted(t, b)
		if income := c.balance(t, c.wallet) - c.earned; income != 0 {
			t.Errorf("the miner received %d udndr with no settlement", income)
		}
	})
}

type firstChain struct {
	t                    *testing.T
	node, rest, id, keys string
	price, miner, wallet string
	client               string // the address of the paying key
	sealing              *ecdh.PrivateKey
	read                 *chainClient
	before, earned       int64 // the balances when the question was asked
	asked                time.Time
	mu                   sync.Mutex
	jid                  string
	commits              map[string]bool
}

func newFirstChain(t *testing.T) *firstChain {
	env := func(name string) string {
		v := os.Getenv("DENDRA_ANSWER_FIRST_" + name)
		if v == "" {
			t.Fatalf("DENDRA_ANSWER_FIRST_%s is not set", name)
		}
		return v
	}
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &firstChain{t: t, node: env("NODE"), rest: env("REST"), id: env("CHAIN_ID"), keys: env("KEYRING_DIR"),
		price: env("PRICE"), miner: env("MINER"), wallet: env("WALLET"), sealing: key, commits: map[string]bool{}}
	c.send("create-miner", c.miner, env("OPERATOR"), "eu", env("STAKE"), hex.EncodeToString(key.PublicKey().Bytes()),
		"--payout-address", c.wallet)
	b := c.gateway(t, t.TempDir(), nil)
	c.read, c.client = b.g.jobs.(*networkJobs).chain, b.g.gwAddr
	// A job draws among the miners registered before its own block (x/jobs/keeper/pool_freeze.go::frozenPoolAnchor).
	registered := c.height()
	b.until("two blocks after the registration", 30*time.Second, func() bool { return c.height() >= registered+2 })
	return c
}

// send broadcasts a transaction of the miner and waits for its block.
func (c *firstChain) send(args ...string) {
	c.t.Helper()
	argv := append(append([]string{"tx", "jobs"}, args...), "--from", c.miner, "--keyring-backend", "test",
		"--keyring-dir", c.keys, "--chain-id", c.id, "--node", c.node, "--gas", "400000", "--gas-prices", c.price, "-y", "-o", "json")
	out, _ := exec.Command("dendrad", argv...).CombinedOutput()
	var sent struct {
		Code   int    `json:"code"`
		TxHash string `json:"txhash"`
	}
	if at := strings.Index(string(out), "{"); at < 0 || json.Unmarshal(out[at:], &sent) != nil || sent.Code != 0 {
		c.t.Errorf("%s was not sent: %s", args[0], out)
		return
	}
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		out, err := exec.Command("dendrad", "query", "tx", sent.TxHash, "--node", c.node, "-o", "json").Output()
		if err == nil && json.Unmarshal(out, &sent) == nil {
			if sent.Code != 0 {
				c.t.Errorf("%s failed in its block: %s", args[0], out)
			}
			return
		}
	}
	c.t.Errorf("%s was not seen in a block", args[0])
}

// gateway starts a gateway on this chain, whose relay commits firstCommitAfter after each deposit.
func (c *firstChain) gateway(t *testing.T, home string, over map[string]string) *settleBench {
	t.Helper()
	b := &settleBench{t: t, dir: home, text: "the answer"}
	answers := b.relayOf(c.sealing)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answers.ServeHTTP(w, r)
		if key, ok := strings.CutPrefix(r.URL.Path, "/req/"); ok && r.Method == http.MethodPost {
			go c.commit(key)
		}
	}))
	t.Cleanup(relay.Close)
	salt := filepath.Join(home, "salt")
	if err := os.WriteFile(salt, []byte(strings.Repeat("s", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"DENDRA_NODE": c.node, "DENDRA_REST_URL": c.rest, "DENDRA_CHAIN_ID": c.id, "DENDRA_KEYRING_DIR": c.keys,
		"DENDRA_SUBSIDY_CLIENT": "client", "DENDRA_CLIENT": "client", gasPriceEnv: c.price,
		"DENDRA_FREE_TIER": "1", "DENDRA_FREE_UDNDR_DAY": "100000000", "DENDRA_FREE_MAX_FEE_UDNDR": "1000000",
		"DENDRA_GAS_RESERVE_UDNDR": "20000", "DENDRA_FREE_POW_BITS": "8", "DENDRA_OUT_ALLOW": "32", "DENDRA_TIMEOUT": "20",
		"DENDRA_IP_SALT_FILE": salt, "DENDRA_QUOTA_FILE": filepath.Join(home, "quota.json"),
		"DENDRA_HOME": filepath.Join(home, "home"), "DENDRA_RELAY": relay.URL,
	}
	for k, v := range over {
		env[k] = v
	}
	cfg, err := loadConfig(envReader(env))
	if err != nil {
		t.Fatal(err)
	}
	b.g = newGateway(cfg, b.log.logf)
	b.g.filter = nil // the content filter asks a classifier: not this bench's subject
	if b.g.gwAddr, err = keyAddress(cfg, "client"); err != nil {
		t.Fatal(err)
	}
	if err := b.g.quota.load(); err != nil {
		t.Fatal(err)
	}
	return b
}

func (c *firstChain) height() int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := c.read.latestHeight(ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	return h
}

const firstCommitAfter = 6 * time.Second

func (c *firstChain) commit(key string) {
	c.mu.Lock()
	c.jid, _, _ = strings.Cut(key, "__")
	c.mu.Unlock()
	time.Sleep(firstCommitAfter)
	hash := func(what string) string {
		sum := sha256.Sum256([]byte(what + key))
		return hex.EncodeToString(sum[:])
	}
	c.mu.Lock()
	c.commits[c.jid] = true
	c.mu.Unlock()
	c.send("create-commit", key, hash("prompt"), hash("embedding"), "result", "--model-id", "bench-work-model",
		"--answer-hash", hash("answer"))
}

// committed says whether the miner has sent the commit of the last question.
func (c *firstChain) committed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.commits[c.jid]
}

func (c *firstChain) state(b *settleBench) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return b.g.jobs.(*networkJobs).chain.jobState(c.jid)
}

func (c *firstChain) balance(t *testing.T, addr string) int64 {
	t.Helper()
	n, err := c.read.balanceUdndr(addr)
	if err != nil {
		t.Fatalf("the balance of %s: %v", addr, err)
	}
	return n
}

func (c *firstChain) ask(b *settleBench) (int, map[string]any, time.Duration) {
	c.before, c.earned, c.asked = c.balance(b.t, c.client), c.balance(b.t, c.wallet), time.Now()
	return b.ask(benchClient)
}

func (c *firstChain) askAnswered(t *testing.T, b *settleBench) (map[string]any, time.Duration) {
	t.Helper()
	code, doc, took := c.ask(b)
	if code != 200 {
		t.Fatalf("HTTP %d after %s, want an answer: %v\n%s", code, took, doc, b.log.String())
	}
	return benchMeta(t, doc), took
}

func (c *firstChain) reservation(b *settleBench) int64 { return b.fee() + 20000*(1+freeSettleTries) }

func (c *firstChain) debitIsCounted(t *testing.T, b *settleBench) {
	t.Helper()
	debit := c.before - c.balance(t, c.client)
	b.money("beside the chain's debit", debit, 0)
	t.Logf("the paying key was debited %d udndr, for an escrow of %d", debit, b.fee())
}

// income waits for the release of the pay, held until the audit draw of the next block. It answers
// 0 when the draw sent the job to an audit, which this chain has no judge for.
func (c *firstChain) income(b *settleBench) int64 {
	for end := time.Now().Add(12 * time.Second); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if income := c.balance(b.t, c.wallet) - c.earned; income != 0 {
			b.t.Logf("the miner received %d udndr", income)
			return income
		}
	}
	b.t.Logf("the miner received nothing yet, the job reads %q", c.state(b))
	return 0
}

// untilFinal plays a question again when its job was drawn for an audit, one time in twenty.
func (c *firstChain) untilFinal(t *testing.T, play func(home string) int64) {
	t.Helper()
	for range 4 {
		if play(t.TempDir()) > 0 || t.Failed() {
			return
		}
		t.Log("the pay is held for an audit: the question is asked again")
	}
	t.Error("no question of four was paid to the miner")
}

// serviceMark reads whether the miner's presence window holds a finished paid job, and whether this
// chain keeps that mark at all (jobs params, presence_service_required).
func (c *firstChain) serviceMark(t *testing.T) (marked, kept bool) {
	t.Helper()
	params, _ := c.read.restJSON(jobsPath+"params", 10)["params"].(map[string]any)
	if required := strField(params, "presence_service_required"); required == "" || required == "0" {
		return false, false
	}
	q := url.Values{"path": {`"/store/jobs/key"`}, "data": {"0x" + hex.EncodeToString([]byte("presence_checks_passed/value/"+c.miner))}}
	resp, err := http.Get(strings.Replace(c.node, "tcp://", "http://", 1) + "/abci_query?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc struct {
		Result struct {
			Response struct {
				Code  int    `json:"code"`
				Value string `json:"value"`
			} `json:"response"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil || doc.Result.Response.Code != 0 {
		t.Fatalf("the presence count could not be read: %v %+v", err, doc)
	}
	raw, err := base64.StdEncoding.DecodeString(doc.Result.Response.Value)
	if err != nil {
		t.Fatal(err)
	}
	for len(raw) > 0 { // PresenceCount.served is field 3
		num, kind, n := protowire.ConsumeTag(raw)
		if n < 0 || kind != protowire.VarintType {
			t.Fatalf("the presence count is not three varints: %x", raw)
		}
		v, m := protowire.ConsumeVarint(raw[n:])
		if m < 0 {
			t.Fatalf("the presence count is cut: %x", raw)
		}
		if num == 3 {
			return v == 1, true
		}
		raw = raw[n+m:]
	}
	return false, true
}
