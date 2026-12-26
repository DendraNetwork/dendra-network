package main

import (
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/hkdf"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/reveal"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/seal"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The sealed key files and the private write live in internal/identity and internal/wire since step 0.
const envelopeMagic = identity.EnvelopeMagic

func gcm(key []byte) (cipher.AEAD, error) { return identity.GCM(key) }
func loadSecret(path, pass, aad string, sealing ...string) ([]byte, error) {
	return identity.LoadSecret(path, pass, aad, sealing...)
}
func sealSecret(raw []byte, pass, aad string) ([]byte, error) {
	return identity.SealSecret(raw, pass, aad)
}
func privateWrite(path string, data []byte) error { return wire.PrivateWrite(path, data) }
func digest(b []byte) string                      { return wire.Digest(b) }

func sessionKey(sk, pk []byte, jid string) ([]byte, error) {
	s, err := ecdh.X25519().NewPrivateKey(sk)
	if err != nil {
		return nil, err
	}
	p, err := ecdh.X25519().NewPublicKey(pk)
	if err != nil {
		return nil, err
	}
	shared, err := s.ECDH(p)
	if err != nil {
		return nil, err
	}
	defer clear(shared)
	out := make([]byte, 32)
	_, err = io.ReadFull(hkdf.New(sha256.New, shared, nil, []byte(jid)), out)
	return out, err
}

type jobStageError struct{ stage, reason string }

func (e jobStageError) Error() string { return e.reason }

// Enable v1 writes only when every supported miner, gateway and device rollback can read
// in-flight v1 answers, including pending gateway deliveries and updates that skip releases.
const writeAnswerV1 = false

// handle opens one job's request, runs it, and returns the sealed response for the relay, the answer's embedding
// commitment, its prompt commitment and its answer hash under weights, the weights hash the commit names
// (miner.commitWeights).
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
	k, err := sessionKey(m.sk, pk, jid)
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
	limit, err := pythonInt(req["max_out"])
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
		answer, out, inTok, outTok, err = m.answerOffered(jid, string(prompt), limit, offer, words)
	} else {
		answer, inTok, outTok, err = m.engine.AnswerLive(string(prompt), limit, 0, words.tell())
		out = []byte(answer)
	}
	if err != nil {
		return nil, "", "", "", jobStageError{"generation", "generation failed"}
	}
	defer clear(out)
	commit, err := m.engine.Embedding(answer)
	if err != nil {
		return nil, "", "", "", jobStageError{"embedding", "embedding failed"}
	}
	// The salt the reveal sends the jurors as psalt (reveal.PromptSalt): it hides the question in pcommit and keys
	// the answer hash, so neither can be computed from the chain alone.
	salt := reveal.PromptSalt(m.sk, jid)
	pcommit := minerPromptCommit(salt, string(prompt), string(out), time.Now())
	// The answer hash binds the exact bytes sealed to the relay below, which the reveal opens and sends the jurors,
	// to this job, this miner, the weights the commit names and the salt (F15, x/jobs/types/answer_hash.go).
	answerHash := jobstypes.AnswerHash(jid, m.id, weights, salt, out)
	n := make([]byte, 12)
	if _, err := rand.Read(n); err != nil {
		return nil, "", "", "", err
	}
	aad := []byte(jid)
	if envelope {
		if aad, err = seal.EnvelopeAAD(jid, k, nonce); err != nil {
			return nil, "", "", "", err
		}
	} else if writeAnswerV1 {
		aad = seal.AnswerAAD(jid, k, nonce)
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

// anchoredResult is the result_commit of the answer's commit under key, from its journal entry e. On a chain that
// reads the answer hash (the commit carries --answer-hash, commitAnswerFlags) it is the hash of the embedding the
// journal holds, under the parts and the salt of the answer hash (G154, x/jobs/types/embedding_hash.go::
// EmbeddingHash): the embedding never leaves this process, so no observer confirms a guessed answer by its cosine,
// and the juror judges the revealed answer, bound by the answer hash. On a chain read below jobs 5
// (commitAnswerReadBelow) it is the embedding, as before. Otherwise, with no answer flag to send (the chain's version
// unread, this process's dendrad without the flag, an entry without an answer hash), it is empty and nothing is
// anchored: a chain that reads the answer hash refuses the vector only after the nodes on its path have seen it, so
// it never leaves on a guess. It is decided at each anchoring by the reading that decides the answer flag (answer,
// read once by the caller), never when the job ran: the hash and the flag go together. An entry that already holds
// a hash is sent as it is.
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
