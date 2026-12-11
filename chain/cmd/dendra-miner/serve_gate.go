package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
)

// The serve gate in the daemon and the judge (internal/models/serve.go). A model is served (its jobs taken, its
// commits sent) only when the gate serves it; the commit then carries the config_hash of the verdict, and every
// inference on the model asks for the registry's context (num_ctx). The declaration asks the same gate
// (models.Declarer), so that a model the machine cannot serve is not declared either.

// commitConfigFlags is presence.CommitConfigFlags, which the tests replace: the help it reads is read once per
// process.
var commitConfigFlags = presence.CommitConfigFlags

// commitAnswerFlags is presence.CommitAnswerFlags, which the tests replace for the same reason.
var commitAnswerFlags = presence.CommitAnswerFlags

// commitAnswerUnread is presence.CommitAnswerUnread, which the juror asks when a commit shows no answer_hash; the
// tests replace it for the same reason.
var commitAnswerUnread = presence.CommitAnswerUnread

// commitAnswerReadBelow is presence.CommitAnswerReadBelow, which the anchoring asks before a primary commit goes
// without the answer flag (crypto.go::miner.anchoredResult); the tests replace it for the same reason.
var commitAnswerReadBelow = presence.CommitAnswerReadBelow

// servingGate is the gate as the daemon and the judge ask it (*models.Gate is one).
type servingGate interface {
	Verdict(c models.Chain, role models.Role, id, engineModel string) models.Verdict
}

var _ servingGate = (*models.Gate)(nil)

// serving is the last verdict on one model and the line last said about it.
type serving struct {
	gate    servingGate
	verdict models.Verdict
	said    string
}

// check asks the gate about model id, served by the engine as engineModel, says a verdict that changed, and
// reports whether the model is served. Without a gate (the mock backend, the tests of other cases) or without a
// model named, nothing is checked and the commit carries no config_hash, as before the gate.
func (s *serving) check(c models.Chain, role models.Role, id, engineModel, who string) bool {
	if s.gate == nil || strings.TrimSpace(id) == "" {
		s.verdict = models.Verdict{}
		return true
	}
	s.verdict = s.gate.Verdict(c, role, id, engineModel)
	if why := s.verdict.Why(); why != s.said {
		s.said = why
		if why == "" {
			fmt.Printf("[%s] %s (%s model): its weights and its configuration agree with the model registry\n", who, id, role)
		} else {
			fmt.Fprintf(os.Stderr, "[%s] %s\n", who, why)
		}
	}
	return s.verdict.Serve
}

// readWeights reads the weights hash of the model the daemon names, for its commits without a gate. Under a gate it
// reads nothing: the gate checked the weights under the engine's name of the model (OLLAMA_MODEL), which the
// registry id (DENDRA_MODEL_ID) need not be, and every commit names the gate's (serving.weights).
func (m *miner) readWeights() {
	if m.serving.gate != nil {
		return
	}
	m.whash = m.weights()
	m.weightsAt = time.Now()
}

// weights is the weights hash a commit names: the one the gate checked for its verdict, or, without a gate (the
// mock backend, the tests of other cases), the one read returns, as before the gate.
func (s *serving) weights(read func() string) string {
	if s.gate == nil {
		return read()
	}
	return s.verdict.WeightsHash
}

// serves reports whether the daemon takes a job on its model now, and sets the context of its inferences.
func (m *miner) serves() bool {
	ok := m.serving.check(&m.chain.Chain, models.RoleWork, m.model, m.engine.Model, "miner")
	m.engine.NumCtx = int(m.serving.verdict.ContextTokens)
	confirmTuningContext(os.Stderr, m.engine.NumCtx)
	return ok
}

// commitWeights is the weights hash the daemon's next answer names (serving.weights). The pass reads it once per
// job, before the inference, and gives the same value to the answer hash (handle) and to the journal entry, whose
// --weights-hash the commit sends: the juror recomputes the answer hash under the weights_hash the commit carries.
func (m *miner) commitWeights() string {
	return m.serving.weights(func() string { return m.whash })
}

// journalEntry is the journal entry of an answer just computed: its commitments, the model and the weights it
// names (commitWeights, read before the inference), the config_hash of the verdict it ran under, and the answer
// hash handle computed under those weights (F15), so that a replay sends what was computed then.
func (m *miner) journalEntry(commit, pc, weights, answerHash string) object {
	e := object{"commit": commit, "pcommit": pc, "ts": time.Now().Unix()}
	if m.model != "" {
		e["model_id"] = m.model
	}
	if weights != "" {
		e["weights_hash"] = weights
	}
	if h := m.serving.verdict.ConfigHash; h != "" {
		e["config_hash"] = h
	}
	if answerHash != "" {
		e["answer_hash"] = answerHash
	}
	return e
}

// judgeServing is the judge worker's two verdicts: its judge model on the judge's engine, and the work model its
// reference generations and its redo re-inferences run on.
type judgeServing struct{ judge, work serving }

func newJudgeServing() judgeServing {
	g := models.ProcessGate()
	return judgeServing{judge: serving{gate: g}, work: serving{gate: g}}
}

// judgeServes reports whether the judge judges now, and sets the context of the judge's calls and of its
// reference generations.
func (w *judgeWorker) judgeServes() bool {
	ok := w.serving.judge.check(&w.chain.Chain, models.RoleJudge, w.model, w.model, "judge")
	w.engine.numCtx = int(w.serving.judge.verdict.ContextTokens)
	w.workServes()
	return ok
}

// workServes reports whether the judge may re-infer on its work model now (DENDRA_MODEL_ID, served by the work
// engine as its reference model), and why not.
func (w *judgeWorker) workServes() (bool, string) {
	ok := w.serving.work.check(&w.chain.Chain, models.RoleWork, strings.TrimSpace(os.Getenv("DENDRA_MODEL_ID")), w.engine.reference.Model, "judge")
	w.engine.reference.NumCtx = int(w.serving.work.verdict.ContextTokens)
	return ok, w.serving.work.verdict.Why()
}
