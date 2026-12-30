package main

import (
	"encoding/base64"
	"errors"
	"sync/atomic"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
)

// The proof of an answer: the reader compares the words he was given with the commit of the miner on the chain. The miner
// seals the salt of its commit beside the answer, and the gateway gives it to the reader who asked, in the same reply, with
// the exact bytes that were sealed when they are not the words shown. The reader needs neither the gateway nor the relay to
// compare again.
//
// The salt also hides the question behind the commit, so it goes nowhere else: no route, no file and no line of the journal
// holds it. The commit of a free question usually comes after its reply. The payment reads it, and compares then, with the
// hashes that this commit can hold: the words and the salt themselves are not kept for it. Only a reply that its reader can
// take up again holds them for longer, sealed (resume.go).

// The states of dendra.proof.
const (
	proofMatch       = "match"       // the miner committed to these words
	proofMismatch    = "mismatch"    // the miner committed to other words
	proofPending     = "pending"     // the commit is not on the chain yet, or was not read
	proofUnavailable = "unavailable" // nothing to compare, for one of the reasons below
)

// The reasons of proofUnavailable.
const (
	reasonNone     = "none"     // the miner sent no proof: it is older, or could not make one
	reasonUnopened = "unopened" // it sent one that does not open
	reasonCommit   = "commit"   // its commit holds no hash of an answer
)

// proofReadS bounds the read of the commit, which holds the reply back.
const proofReadS = 3

// proofMismatches counts the answers of this process that were compared, for the reply or by the payment, and that their miner
// did not commit to. proofsUnopened counts those that came with a proof that does not open.
var proofMismatches, proofsUnopened atomic.Int64

// openedAnswer is what one member of the committee sealed.
type openedAnswer struct {
	miner, model string
	bytes        []byte // before the envelope is read or a padding is taken off
	salt         string // "" without a proof that opens

	unopened bool         // there is a proof, and it does not open
	counted  *atomic.Bool // its mismatch is counted: the reply and the payment both compare
}

// expectedCommit is what the commit to an answer should hold, for each of the weights that it can name.
type expectedCommit struct {
	miner, model string
	hashes       map[string]string // by weights
	counted      *atomic.Bool
}

// keepOpened keeps the bytes of an answer that opened, with its proof.
func (sub *submission) keepOpened(member string, result sealed, field seal.ProofField) {
	delete(sub.opened, member)
	if sub.opened == nil {
		return
	}
	aead, err := aesGCM(sub.keys[member])
	if err != nil {
		return
	}
	raw, _, err := seal.OpenAnswerBytes(aead, sub.jid, sub.promptNonce[member], seal.Sealed{Nonce: result.nonce, CT: result.ct})
	if err != nil {
		return
	}
	salt, err := field.Open(sub.jid, sub.keys[member], sub.promptNonce[member])
	sub.opened[member] = openedAnswer{miner: member, model: sub.servedModel, bytes: raw, salt: salt, unopened: err != nil && !errors.Is(err, seal.ErrNoProof)}
}

// openedFor is what the member that gave this answer sealed. Several can have given it: a proof is worth more than none.
func (sub *submission) openedFor(answer *string, results map[string]*string) *openedAnswer {
	found := &openedAnswer{}
	for _, member := range sub.committee {
		if text := results[member]; answer != nil && text != nil && *text == *answer && found.salt == "" {
			*found = sub.opened[member]
		}
	}
	return found
}

// expect gives the hash of the answer for these weights.
func (a *openedAnswer) expect(jid string, weights ...string) *expectedCommit {
	if a.counted == nil {
		a.counted = new(atomic.Bool)
	}
	e := &expectedCommit{miner: a.miner, model: a.model, hashes: map[string]string{}, counted: a.counted}
	for _, w := range weights {
		e.hashes[w] = seal.AnswerHash(jid, a.miner, w, a.salt, a.bytes)
	}
	return e
}

// commitWeights are the weights that a commit names, "" for none.
func commitWeights(commit map[string]any) string {
	named, _ := gField(commit, "weightsHash", "weights_hash")
	weights, _ := named.(string)
	return weights
}

// compareCommit compares what is expected with a commit read under the key of its miner. The state is proofPending when the
// document is not that commit, and proofUnavailable when it holds no hash of an answer or names weights that nothing is
// expected for. A mismatch is counted and said once.
func (c *chainClient) compareCommit(jid string, a *expectedCommit, commit map[string]any) (state, hash, weights string) {
	// The same rule as sites/app/proof.js::readCommit: a commit says whose it is.
	if !matchesID(commit, "job_id", "jobId", jid+"__"+a.miner) || !matchesModel(commit, a.model) {
		return proofPending, "", ""
	}
	named, _ := gField(commit, "answerHash", "answer_hash")
	hash, _ = named.(string)
	weights = commitWeights(commit)
	expected, known := a.hashes[weights]
	switch {
	case !known || !seal.IsAnswerHash(hash):
		return proofUnavailable, "", ""
	case hash == expected:
		return proofMatch, hash, weights
	}
	if a.counted.CompareAndSwap(false, true) {
		c.logf("job %s: the answer that %s sealed is not the one it committed to on the chain (%d since the start)", jid, a.miner, proofMismatches.Add(1))
	}
	return proofMismatch, hash, weights
}

// compareLater gives the payment of this meter what it compares with the commit, which can name any of these weights, or
// none. An answer without a proof has nothing to compare.
func (m *txMeter) compareLater(jid string, a *openedAnswer, weights []string) {
	if m == nil || a == nil || a.salt == "" {
		return
	}
	expected := a.expect(jid, append([]string{""}, weights...)...)
	m.mu.Lock()
	m.uncompared = expected
	m.mu.Unlock()
}

// toCompare is what still waits for its commit, or nil.
func (m *txMeter) toCompare() *expectedCommit {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uncompared
}

// forgetAnswer is called when nothing is left to compare.
func (m *txMeter) forgetAnswer() {
	m.mu.Lock()
	m.uncompared = nil
	m.mu.Unlock()
}

// sawCommit is told each commit that the payment reads. compareCommit leaves those of the other miners.
func (m *txMeter) sawCommit(c *chainClient, jid string, commit map[string]any) {
	a := m.toCompare()
	if a == nil {
		return
	}
	if state, _, _ := c.compareCommit(jid, a, commit); state != proofPending {
		m.forgetAnswer()
	}
}

// compareLast reads the commit of a job that is over, when the payment did not: another one paid it.
func (m *txMeter) compareLast(c *chainClient, jid string) {
	a := m.toCompare()
	if a == nil {
		return
	}
	if commit, got := c.commitOf(jid+"__"+a.miner, proofReadS); got == readThere {
		m.sawCommit(c, jid, commit)
	}
	m.forgetAnswer()
}

// proofMeta is dendra.proof. The page reads it.
type proofMeta struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"` // of proofUnavailable
	// The member of the committee that gave the answer, when dendra.miner_id does not name it.
	MinerID     string  `json:"miner_id,omitempty"`
	Salt        string  `json:"salt,omitempty"`
	AnswerHash  string  `json:"answer_hash,omitempty"` // as the chain holds it
	WeightsHash *string `json:"weights_hash,omitempty"`
	Sealed      string  `json:"sealed,omitempty"` // in base64, when the words shown are other bytes: to be hashed, never shown
}

// proofMeta compares the answer with the commit of its miner. shown is what the reader is given. nil is an engine that keeps
// nothing of what was sealed.
func (g *gateway) proofMeta(r *jobResult, shown string) *proofMeta {
	if r == nil || r.opened == nil {
		return nil
	}
	if r.opened.unopened {
		g.logf("job %s: the proof that %s sent beside its answer does not open (%d since the start)", r.JID, r.opened.miner, proofsUnopened.Add(1))
		return &proofMeta{State: proofUnavailable, Reason: reasonUnopened}
	}
	if r.opened.salt == "" {
		return &proofMeta{State: proofUnavailable, Reason: reasonNone}
	}
	m := &proofMeta{State: proofPending, Salt: r.opened.salt}
	if len(r.Committee) > 1 {
		m.MinerID = r.opened.miner
	}
	if string(r.opened.bytes) != shown || !utf8.Valid(r.opened.bytes) {
		m.Sealed = base64.StdEncoding.EncodeToString(r.opened.bytes)
	}
	if commit, got := g.payer.commitOf(r.JID+"__"+r.opened.miner, proofReadS); got == readThere {
		var weights string
		expected := r.opened.expect(r.JID, commitWeights(commit))
		expected.model = r.ServedModel
		switch m.State, m.AnswerHash, weights = g.payer.compareCommit(r.JID, expected, commit); m.State {
		case proofUnavailable:
			return &proofMeta{State: proofUnavailable, Reason: reasonCommit}
		case proofMatch, proofMismatch:
			m.WeightsHash = &weights
		}
	}
	if !g.cfg.exposeMeta { // the rest names the job
		return &proofMeta{State: m.State}
	}
	return m
}
