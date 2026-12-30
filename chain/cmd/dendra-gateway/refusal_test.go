package main

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// Bench of a miner whose own content check keeps the answer: it leaves a sealed notice at the relay, and no commitment.

// refusalNotice is what the miner leaves (cmd/dendra-miner/crypto.go::handle).
func refusalNotice(jid string, key, promptNonce []byte) map[string]any {
	aead, _ := seal.AESGCM(key)
	nonce := make([]byte, aead.NonceSize())
	rand.Read(nonce)
	return map[string]any{"nonce": hex.EncodeToString(nonce), "ct": hex.EncodeToString(aead.Seal(nil, nonce, nil, seal.RefusalAAD(jid, promptNonce)))}
}

func (s *scribe) refuse() {
	s.relay.mu.Lock()
	defer s.relay.mu.Unlock()
	s.relay.answer = refusalNotice(s.relay.jid, s.key, s.nonce)
}

// The reader is told at once, where the wait for an answer would go on for minutes. Nobody is paid, the model is not noted
// as slow, and the words that were shown do not come back.
func TestTheReaderIsToldThatTheMinerKeptTheAnswer(t *testing.T) {
	b := newWordsBench(t, nil, nil)
	b.closesAt(80)
	b.g.cfg.timeoutSet = false
	left := make(chan bool)
	b.relay.miner = func(s *scribe) {
		s.write("take the vx ")
		<-left
		s.refuse()
	}
	r := b.question(askWords)
	value := r.resumeValue()
	r.until("words")
	began := time.Now()
	close(left)
	if got := r.rest(); got != "role, accepted, writing, error illegal_content" {
		t.Errorf("the reply is %s", got)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the reader waited %s after the refusal", took)
	}
	if !strings.Contains(r.last, `"dendra":{`) {
		t.Errorf("the refusal carries no dendra block, by which the page tells it from a refused question: %s", r.last)
	}
	again := b.resume(value, 1)
	if got := again.rest(); got != "role, error illegal_content" || strings.Contains(strings.Join(again.raw, "\n"), "vx") {
		t.Errorf("the reader who comes back has %s", got)
	}
	if n := b.lines("paid"); n != 0 {
		t.Errorf("%d payment(s) for an answer that was kept", n)
	}
	if _, noted := b.g.speed.seen[modelID]; noted {
		t.Error("a refusal is noted as the time of an answer")
	}
	if !strings.Contains(b.log.String(), "the content check of the miner kept the answer") || strings.Contains(b.log.String(), "showed words") {
		t.Errorf("the journal says:\n%s", b.log.String())
	}
}

// Without live words the refusal has its own status, as the one of the gateway's check.
func TestAKeptAnswerHasTheStatusOfARefusal(t *testing.T) {
	b := newWordsBench(t, nil, (*scribe).refuse)
	code, body, reply := b.reply(`"stream":false`)
	failure, _ := body["error"].(map[string]any)
	if meta, _ := body["dendra"].(map[string]any); code != 403 || failure["code"] != "illegal_content" || meta["payment"] == nil {
		t.Errorf("HTTP %d %s", code, reply)
	}
	for name, ask := range map[string]func(*networkJobs) (*jobResult, error){
		"a flat price":  func(n *networkJobs) (*jobResult, error) { return n.quick("hi", 500, 100, "payer", "", 1) },
		"a metered one": func(n *networkJobs) (*jobResult, error) { return n.quickMetered("hi", 100, 1, 32, "payer", "", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			b := newWordsBench(t, nil, (*scribe).refuse)
			n := *b.g.jobs.(*networkJobs)
			n.onlyAnswered = true
			if r, err := ask(&n); err != nil || r.Answer != nil || !r.refused {
				t.Errorf("%+v %v", r, err)
			}
		})
	}
}

// The wait ends with the notice, and with nothing that only looks like one.
func TestTheWaitEndsWithTheNotice(t *testing.T) {
	const eighty = `,"job_early_expiry_blocks":"80"`
	for name, c := range map[string]struct {
		lateWait
		least, most time.Duration
	}{
		"the notice of the miner":       {lateWait{params: eighty, timeout: 240, after: 20 * time.Second, notice: "job1"}, 20 * time.Second, 24 * time.Second},
		"after the first wait":          {lateWait{params: eighty, timeout: 240, after: 300 * time.Second, notice: "job1"}, 300 * time.Second, 304 * time.Second},
		"the notice of another job":     {lateWait{params: eighty, timeout: 240, after: 20 * time.Second, notice: "job2"}, 388 * time.Second, 398 * time.Second},
		"one of two, the other silent":  {lateWait{params: eighty, timeout: 240, after: 20 * time.Second, notice: "job1", members: 2}, 388 * time.Second, 398 * time.Second},
		"a journal that is read again":  {lateWait{timeout: 240, after: 20 * time.Second, notice: "job1", set: func(s *submission) { s.refused = nil }}, 240 * time.Second, 244 * time.Second},
		"an operator who chose to wait": {lateWait{timeout: 700, chosen: true, after: 20 * time.Second, notice: "job1"}, 20 * time.Second, 24 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			if waited, answered := c.run(t); answered || waited < c.least || waited > c.most {
				t.Errorf("answered %v after %s, want none between %s and %s", answered, waited, c.least, c.most)
			}
		})
	}
}
