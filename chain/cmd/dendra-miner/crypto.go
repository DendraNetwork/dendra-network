package main

import (
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/contentfloor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func gcm(key []byte) (cipher.AEAD, error) { return identity.GCM(key) }
func loadSecret(path, pass, aad string, sealing ...string) ([]byte, error) {
	return identity.LoadSecret(path, pass, aad, sealing...)
}
func privateWrite(path string, data []byte) error { return wire.PrivateWrite(path, data) }
func digest(b []byte) string                      { return wire.Digest(b) }

type jobStageError struct{ stage, reason string }

func (e jobStageError) Error() string { return e.reason }

// A refusal closes the job. Its sealed notice has no answer, proof or token counts.
type contentRefusal string

func (r contentRefusal) Error() string { return string(r) }

// handle opens one request and returns its sealed answer and commitments.
func (m *miner) handle(jid string, req object, weights string) (object, string, string, string, error) {
	decode := func(name string) ([]byte, error) { return hex.DecodeString(text(req[name])) }
	pk, err := decode("client_eph_pk")
	if err != nil {
		return nil, "", "", "", jobStageError{"decrypt", "invalid request envelope"}
	}
	nonce, err := decode("nonce")
	if err != nil {
		return nil, "", "", "", jobStageError{"decrypt", "invalid request envelope"}
	}
	ct, err := decode("ct")
	if err != nil {
		return nil, "", "", "", jobStageError{"decrypt", "invalid request envelope"}
	}
	k, err := reveal.SessionKey(m.sk, pk, jid)
	if err != nil {
		return nil, "", "", "", jobStageError{"decrypt", "invalid request envelope"}
	}
	defer clear(k)
	a, err := gcm(k)
	if err != nil {
		return nil, "", "", "", jobStageError{"decrypt", "invalid request envelope"}
	}
	if len(nonce) != a.NonceSize() {
		return nil, "", "", "", jobStageError{"decrypt", "invalid request envelope nonce"}
	}
	prompt, err := a.Open(nil, nonce, ct, []byte(jid))
	if err != nil {
		return nil, "", "", "", jobStageError{"decrypt", "request envelope did not open"}
	}
	defer clear(prompt)
	if !utf8.Valid(prompt) {
		return nil, "", "", "", jobStageError{"decrypt", "request envelope contains invalid text"}
	}
	refuse := func(category string) (object, string, string, string, error) {
		n := make([]byte, a.NonceSize())
		rand.Read(n)
		notice := a.Seal(nil, n, nil, seal.RefusalAAD(jid, nonce))
		return object{"nonce": hex.EncodeToString(n), "ct": hex.EncodeToString(notice)}, "", "", "", contentRefusal(category)
	}
	question := string(prompt)
	if category := contentfloor.Category(question); category != "" {
		return refuse(category)
	}
	limit, err := wire.OutputCap(req)
	if err != nil {
		return nil, "", "", "", jobStageError{"decrypt", "invalid request envelope"}
	}
	// The client may ask to read the words while the model writes them. The answer sealed below stays the only answer.
	words, answered := m.openLive(jid, k, req), false
	defer func() { words.end(answered) }()
	var answer string
	var out []byte // the bytes sealed: the answer, or the envelope around it
	var inTok, outTok int
	// A miner whose model may not search answers as if nothing was offered: the gateway reads that as such, and every juror
	// can judge a plain text.
	offer := seal.OfferOf(k, nonce)
	envelope := offer.Envelope() && m.search.allows(m.engine.Model)
	if envelope {
		answer, out, inTok, outTok, err = m.answerOffered(jid, question, limit, offer, words)
	} else {
		answer, inTok, outTok, err = m.engine.AnswerLive(question, limit, 0, words.tell())
		out = []byte(answer)
	}
	if err != nil {
		return nil, "", "", "", jobStageError{"generation", "generation failed"}
	}
	defer clear(out)
	if category := contentfloor.Category(answer); category != "" {
		return refuse(category)
	}
	commit, err := m.engine.Embedding(answer)
	if err != nil {
		return nil, "", "", "", jobStageError{"embedding", "embedding failed"}
	}
	// The salt the reveal sends the jurors as psalt (reveal.PromptSalt): it hides the question in pcommit and keys
	// the answer hash, so neither can be computed from the chain alone.
	salt := reveal.PromptSalt(m.sk, jid)
	pcommit := minerPromptCommit(salt, question, string(out), time.Now())
	// The answer hash binds the exact bytes sealed to the relay below, which the reveal opens and sends the jurors,
	// to this job, this miner, the weights the commit names and the salt (F15, x/jobs/types/answer_hash.go).
	answerHash := jobstypes.AnswerHash(jid, m.id, weights, salt, out)
	n := make([]byte, 12)
	if _, err := rand.Read(n); err != nil {
		return nil, "", "", "", err
	}
	// Devices with older software still open ordinary answers with the job id alone.
	aad := []byte(jid)
	if envelope {
		if aad, err = seal.EnvelopeAAD(jid, k, nonce); err != nil {
			return nil, "", "", "", err
		}
	}
	sealed := a.Seal(nil, n, out, aad)
	answered = true
	body := object{"nonce": hex.EncodeToString(n), "ct": hex.EncodeToString(sealed), "in_tok": inTok, "out_tok": outTok}
	if m.search.can(m.engine.Model) {
		body["web_search"] = true // for the gateway, which offers a search while enough miners can make one
	}
	addProof(body, jid, k, nonce, salt)
	return body, commit, pcommit, answerHash, nil
}

// proofRoom is the longest sealed answer, in hexadecimal figures, that leaves room for a proof in one deposit to the relay
// (cmd/dendra-relay/config.go::maxBody).
const proofRoom = 1<<20 - 1024

// addProof puts the salt of the answer hash beside the sealed answer, sealed for the requester alone, who can then compare
// the words he reads with the commit. An answer without a proof is a good answer: nothing here stops it.
func addProof(body object, jid string, key, promptNonce []byte, salt string) {
	if len(text(body["ct"])) > proofRoom {
		return
	}
	if proof, err := seal.SealProof(jid, key, promptNonce, salt); err == nil {
		body["proof"] = object(proof.Field())
	}
}

// anchoredResult rebuilds the commitment from the journal at send time.
// The answer flag and the embedding hash must come from the same capability check.
func (m *miner) anchoredResult(key string, e object, answer []string) string {
	commit := text(e["commit"])
	if jobstypes.IsAnswerHash(commit) {
		return commit
	}
	if len(answer) == 0 {
		if commitAnswerReadBelow() {
			return commit
		}
		return ""
	}
	jid := strings.TrimSuffix(key, "__"+m.id)
	return jobstypes.EmbeddingHash(jid, m.id, text(e["weights_hash"]), reveal.PromptSalt(m.sk, jid), commit)
}
