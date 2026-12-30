package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// Bench of a miner that answers after DENDRA_TIMEOUT, while the chain can still pay it.

const (
	lateBlock = 5030 * time.Millisecond // what a block takes on the network
	lateOpen  = 1000                    // the block of the opening
)

// lateWait is one wait in the clock of a bubble: the miner answers so long after the question, and the chain grows by one
// block every lateBlock. run gives how long the gateway waited, and whether it has the answer.
type lateWait struct {
	params  string // of the chain, beside the mode
	timeout int
	after   time.Duration           // 0: never
	chosen  bool                    // the operator set DENDRA_TIMEOUT
	height  func(time.Duration) int // of the chain, 0 when the node gives none; nil: a block every lateBlock
	members int
	notice  string // of this job, that the content check of the miner kept the answer: left in place of the answer
	set     func(*submission)
}

func (c lateWait) run(t *testing.T) (waited time.Duration, answered bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		asked := time.Now()
		reply := func(code int, body string) *http.Response {
			return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
		}
		n := &networkJobs{cfg: &config{env: envReader(map[string]string{restURLEnv: "http://node"}), timeoutSet: c.chosen}, logf: func(string, ...any) {}}
		n.chain, n.relay = newChainClient(n.cfg, n.logf), newRelayClient("http://relay", "", nil)
		n.chain.http.Transport = roundTrip(func(r *http.Request) *http.Response {
			if strings.HasSuffix(r.URL.Path, "/params") {
				return reply(200, `{"params":{"verification_mode":1`+c.params+`}}`)
			}
			height := lateHeight(time.Since(asked))
			if c.height != nil {
				height = c.height(time.Since(asked))
			}
			if height == 0 {
				return reply(503, "")
			}
			return reply(200, `{"block":{"header":{"height":"`+strconv.Itoa(height)+`"}}}`)
		})
		key := make([]byte, 32)
		aead, _ := seal.AESGCM(key)
		nonce := make([]byte, aead.NonceSize())
		rand.Read(nonce)
		answer, _ := json.Marshal(map[string]string{"nonce": hex.EncodeToString(nonce), "ct": hex.EncodeToString(aead.Seal(nil, nonce, []byte("late"), []byte("job1")))})
		promptNonce := make([]byte, aead.NonceSize())
		if c.notice != "" {
			answer, _ = json.Marshal(refusalNotice(c.notice, key, promptNonce))
		}
		n.relay.http.Transport = roundTrip(func(r *http.Request) *http.Response {
			if c.after > 0 && time.Since(asked) >= c.after && strings.HasSuffix(r.URL.Path, "__dm1") {
				return reply(200, string(answer))
			}
			return reply(404, "")
		})
		sub := &submission{jid: "job1", committee: []string{"dm1", "dm2"}[:max(c.members, 1)], keys: map[string][]byte{"dm1": key, "dm2": key}, promptNonce: map[string][]byte{"dm1": promptNonce}, refused: map[string]bool{}}
		sub.height = lateOpen
		if c.set != nil {
			c.set(sub)
		}
		results := n.waitAnswer(sub, c.timeout)
		waited, answered = time.Since(asked), results["dm1"] != nil && *results["dm1"] == "late"
	})
	return waited, answered
}

// lateHeight is the height of the chain of the bench, so long after the opening.
func lateHeight(after time.Duration) int { return lateOpen + int(after/lateBlock) }

// The wait ends with the job. 80 blocks are about 402 s, and 78 of them 392 s.
func TestTheWaitEndsWithTheJob(t *testing.T) {
	const eighty = `,"job_early_expiry_blocks":"80"`
	for name, c := range map[string]struct {
		lateWait
		answered    bool
		least, most time.Duration
	}{
		"an answer in time":            {lateWait{params: eighty, timeout: 240, after: 100 * time.Second}, true, 100 * time.Second, 104 * time.Second},
		"an answer at 250 s":           {lateWait{params: eighty, timeout: 240, after: 250 * time.Second}, true, 250 * time.Second, 254 * time.Second},
		"an answer at 390 s":           {lateWait{params: eighty, timeout: 240, after: 390 * time.Second}, true, 390 * time.Second, 393 * time.Second},
		"no answer":                    {lateWait{params: eighty, timeout: 240}, false, 388 * time.Second, 398 * time.Second},
		"an answer that is never paid": {lateWait{params: eighty, timeout: 240, after: 402 * time.Second}, false, 388 * time.Second, 398 * time.Second},
		"a chain that closes nothing":  {lateWait{timeout: 240, after: 250 * time.Second}, false, 240 * time.Second, 244 * time.Second},
		"a rule that is off":           {lateWait{params: `,"job_early_expiry_blocks":"0"`, timeout: 240}, false, 240 * time.Second, 244 * time.Second},
		"a rule that cannot be read":   {lateWait{params: `,"job_early_expiry_blocks":"-80"`, timeout: 240}, false, 240 * time.Second, 244 * time.Second},
		"a rule past every number":     {lateWait{params: `,"job_early_expiry_blocks":"9223372036854775807"`, timeout: 240}, false, 240 * time.Second, 244 * time.Second},
		"a job that ends before":       {lateWait{params: `,"job_early_expiry_blocks":"20"`, timeout: 240, after: 230 * time.Second}, true, 230 * time.Second, 234 * time.Second},
		"a very long rule":             {lateWait{params: `,"job_early_expiry_blocks":"100000"`, timeout: 240}, false, 598 * time.Second, 602 * time.Second},
		"a node without a height":      {lateWait{params: eighty, timeout: 240, height: func(time.Duration) int { return 0 }}, false, 298 * time.Second, 306 * time.Second},
		"a node that hangs": {lateWait{params: eighty, timeout: 240, height: func(time.Duration) int {
			time.Sleep(4 * time.Second)
			return 0
		}}, false, 298 * time.Second, 312 * time.Second},
		"a chain that stands still": {lateWait{params: eighty, timeout: 240, height: func(time.Duration) int { return lateOpen + 3 }}, false, 298 * time.Second, 306 * time.Second},
		"a chain that stops": {lateWait{params: eighty, timeout: 240, height: func(after time.Duration) int {
			return lateHeight(min(after, 280*time.Second))
		}}, false, 338 * time.Second, 346 * time.Second},
		"a chain that stops for a while": {lateWait{params: eighty, timeout: 240, after: 380 * time.Second, height: func(after time.Duration) int {
			if after > 250*time.Second && after < 295*time.Second {
				after = 250 * time.Second
			}
			return lateHeight(after)
		}}, true, 380 * time.Second, 384 * time.Second},
		"a node far behind that catches up":        {lateWait{params: eighty, timeout: 240, after: 390 * time.Second, height: func(after time.Duration) int { return int(after / time.Second) }}, true, 390 * time.Second, 394 * time.Second},
		"a chain that stands still, and an answer": {lateWait{params: eighty, timeout: 240, after: 270 * time.Second, height: func(time.Duration) int { return lateOpen }}, true, 270 * time.Second, 274 * time.Second},
		"a short wait of the operator":             {lateWait{params: eighty, timeout: 30, chosen: true, after: 60 * time.Second}, false, 30 * time.Second, 34 * time.Second},
		"the default, set by the operator":         {lateWait{params: eighty, timeout: 240, chosen: true}, false, 240 * time.Second, 244 * time.Second},
		"a longer wait of the operator":            {lateWait{params: eighty, timeout: 700, chosen: true, after: 690 * time.Second}, true, 690 * time.Second, 694 * time.Second},
		"no wait at all":                           {lateWait{params: eighty}, false, 0, 0},
		"an opening that was not read":             {lateWait{params: eighty, timeout: 240, set: func(s *submission) { s.height = 0 }}, false, 240 * time.Second, 244 * time.Second},
		"a question that no miner has":             {lateWait{params: eighty, timeout: 240, set: func(s *submission) { s.undelivered = s.committee }}, false, 240 * time.Second, 244 * time.Second},
		"one of two answered":                      {lateWait{params: eighty, timeout: 240, after: 100 * time.Second, members: 2}, true, 240 * time.Second, 244 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			if waited, answered := c.run(t); answered != c.answered || waited < c.least || waited > c.most {
				t.Errorf("answered %v after %s, want %v between %s and %s", answered, waited, c.answered, c.least, c.most)
			}
		})
	}
}

// closesAt makes the fake chain close a job that nobody served so many blocks after its opening, which is in block 9.
func (b *settleBench) closesAt(blocks int) {
	b.t.Helper()
	chain := strings.Replace(settleBenchChain, `"verification_mode":1`, fmt.Sprintf(`"verification_mode":1,"job_early_expiry_blocks":"%d"`, blocks), 1)
	if err := os.WriteFile(filepath.Join(b.dir, "bin", "dendrad"), []byte(chain), 0700); err != nil {
		b.t.Fatal(err)
	}
}

// An answer that comes after DENDRA_TIMEOUT reaches its reader, and is paid once, in each way of asking.
func TestALateAnswerIsGivenAndPaid(t *testing.T) {
	late := func(t *testing.T) *wordsBench {
		b := newWordsBench(t, map[string]string{"DENDRA_TIMEOUT": "1"}, func(s *scribe) {
			time.Sleep(3 * time.Second)
			s.answer("one two")
		})
		b.closesAt(80)
		b.g.cfg.timeoutSet = false // a short default
		return b
	}
	t.Run("a free question", func(t *testing.T) {
		b := late(t)
		r := b.question(askWords)
		if got := r.rest(); got != "role, accepted, finish stop, tail replayed, done" || r.screen != "one two" {
			t.Errorf("the reply is %s with %q on the screen", got, r.screen)
		}
		b.paidOnce()
		b.money("after the payment", b.fee()+openGasPaid+settleGasPaid, 0)
		if seen := b.g.speed.seen[modelID].seconds; seen < 3 {
			t.Errorf("the model is noted as answering in %.1f s", seen)
		}
	})
	for name, ask := range map[string]func(*networkJobs) (*jobResult, error){
		"a flat price":  func(n *networkJobs) (*jobResult, error) { return n.quick("hi", 500, 100, "payer", "", 1) },
		"a metered one": func(n *networkJobs) (*jobResult, error) { return n.quickMetered("hi", 100, 1, 32, "payer", "", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			b := late(t)
			if r, err := ask(b.g.jobs.(*networkJobs)); err != nil || r.Answer == nil || *r.Answer != "one two" {
				t.Errorf("%+v %v", r, err)
			}
		})
	}
}

// A miner that never answers: the reader is told once the job cannot be paid any more, the slot and the money are free
// again, and the model is noted for the whole wait.
func TestASilentMinerIsLeftWithItsJob(t *testing.T) {
	b := newWordsBench(t, map[string]string{"DENDRA_TIMEOUT": "1"}, func(*scribe) {})
	b.closesAt(80)
	b.g.cfg.timeoutSet = false // a short default
	r := b.question(askWords)
	r.until("accepted")
	b.set("height", strconv.Itoa(9+80-3))
	time.Sleep(7 * time.Second)
	if _, _, held, _ := b.g.quota.budgetState(); held == 0 || len(r.seen) != 2 {
		t.Errorf("the question is over one block too early: %q, %d held", r.seen, held)
	}
	b.set("height", strconv.Itoa(9+80-2))
	if got := r.rest(); got != "role, accepted, error no_committee_response" {
		t.Errorf("the reply is %s", got)
	}
	b.until("the end of the question", 5*time.Second, func() bool {
		_, _, held, _ := b.g.quota.budgetState()
		return held == 0
	})
	if seen := b.g.speed.seen[modelID].seconds; seen < 7 {
		t.Errorf("the model is noted as silent for %.1f s", seen)
	}
}

// The generator of internal questions waits for DENDRA_TIMEOUT and no longer, whatever the chain allows.
func TestAWorkloadWaitsNoLonger(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, false) // the relay never gives the answer
	path := filepath.Join(dir, "dendrad")
	chain, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(chain), `"verification_mode":`, `"job_early_expiry_blocks":"80","verification_mode":`, 1)), 0700); err != nil {
		t.Fatal(err)
	}
	if early := g.payer.payableUntil(100); early != 178 {
		t.Fatalf("the bench measures nothing: %d", early)
	}
	over := make(chan int, 1)
	start := time.Now()
	go func() { over <- deliveryPost(t, g, workloadPath).Code }()
	select {
	case code := <-over:
		if code == 200 || time.Since(start) < time.Second {
			t.Errorf("HTTP %d after %s", code, time.Since(start))
		}
	case <-time.After(20 * time.Second):
		t.Error("a workload still waits 20 s after a limit of one")
	}
}

// A wait that the operator chose is the limit, whatever the chain would still pay.
func TestTheOperatorChoosesTheWait(t *testing.T) {
	for value, chosen := range map[string]bool{"": false, "240": true, "30": true} {
		if c, err := loadConfig(envReader(map[string]string{"DENDRA_TIMEOUT": value})); err != nil || c.timeoutSet != chosen {
			t.Errorf("DENDRA_TIMEOUT=%q: %v", value, err)
		}
	}
	b := newWordsBench(t, map[string]string{"DENDRA_TIMEOUT": "1"}, func(*scribe) {})
	b.closesAt(80)
	start := time.Now()
	if got := b.question(askWords).rest(); got != "role, accepted, error no_committee_response" || time.Since(start) > 4*time.Second {
		t.Errorf("the reply is %s after %s", got, time.Since(start))
	}
}

// The gateway pays while the visitors have every seat, and its payments take none of them.
func TestAPaymentNeedsNoSeat(t *testing.T) {
	b := newSettleBench(t, t.TempDir(), nil)
	lim := freeLimits{maxInflight: b.g.cfg.freeMaxInflight, maxInflightIP: 1}
	visitor := func(n int) bool {
		fail, _ := b.g.quota.admit(ask(fmt.Sprintf("q%d", n), fmt.Sprintf("a%d", n), 10, 100), lim, balanceOf(1<<40))
		return fail == nil
	}
	for n := 1; n < lim.maxInflight; n++ {
		if !visitor(n) {
			t.Fatalf("visitor %d is refused", n)
		}
	}
	early, ok := b.g.reserveSettlement("job1", b.g.cfg.subsidyClient)
	if !ok {
		t.Fatal("a payment is refused with a seat left")
	}
	if !visitor(lim.maxInflight) {
		t.Error("a payment has the seat of a visitor")
	}
	late, ok := b.g.reserveSettlement("job2", b.g.cfg.subsidyClient)
	if !ok {
		t.Fatal("a payment is refused because the visitors have every seat")
	}
	_, _, before, _ := b.g.quota.budgetState()
	early(nil)
	late(nil)
	if _, _, held, _ := b.g.quota.budgetState(); before-held != 2*b.g.cfg.gasReserve {
		t.Errorf("%d udndr held for two payments, want %d", before-held, 2*b.g.cfg.gasReserve)
	}
	if visitor(lim.maxInflight + 1) {
		t.Error("the end of a payment gave a seat that it did not have")
	}
}
