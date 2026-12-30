package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

// Check eligibility in both the daemon and the judge before using a registered model.

// commitConfigFlags is presence.CommitConfigFlags, which the tests replace: the help it reads is read once per
// process.
var commitConfigFlags = presence.CommitConfigFlags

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

// Check the registry id against the model actually served by the engine.
func (s *serving) check(c models.Chain, role models.Role, id, engineModel, who string) bool {
	if s.gate == nil || strings.TrimSpace(id) == "" {
		s.verdict = models.Verdict{}
		return true
	}
	s.verdict = s.gate.Verdict(c, role, id, engineModel)
	if why := s.verdict.Why(); why != s.said {
		s.said = why
		if why == "" {
			fmt.Printf("[%s] %s (%s model): its weights and its configuration agree with the model registry\n", who, workmodel.Display(id), role)
		} else {
			fmt.Fprintf(os.Stderr, "[%s] %s\n", who, workmodel.Display(why))
		}
	}
	return s.verdict.Serve
}

// Reuse the gate's weights check because the engine can serve a model under a different name.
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

// Use the verified weights for the next commitment.
func (m *miner) commitWeights() string {
	return m.serving.weights(func() string { return m.whash })
}

// Save the commitments needed to retry delivery without regenerating the answer.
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

type judgeServing struct{ judge, work serving }

func newJudgeServing() judgeServing {
	g := models.ProcessGate()
	return judgeServing{judge: serving{gate: g}, work: serving{gate: g}}
}

// Check judge readiness and apply the context chosen by the registry.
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
