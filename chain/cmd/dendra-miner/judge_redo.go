package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// An open redo jury before jobs version 5 commits each juror's answer vector.
// Later juries use the verdict from the same judgement. The anchor determines which rule applies.

func (w *judgeWorker) redoKey(id string) string { return id + "__redo__" + w.chain.ID }

// An open redo jury can progress independently of the audit seat.
func (w *judgeWorker) redoInTheOpen(o judgeObservation) (open, settled bool, err error) {
	if !o.audit.onRedo || o.audit.redoAt == 0 {
		return false, false, nil
	}
	latest, err := w.chain.latestHeight()
	if err != nil {
		return false, false, err
	}
	if _, err := w.sealedBox(); err != nil {
		return false, false, err
	}
	c, err := w.juryClockAt(w.seat(o.id, sealbox.JuryRedo), o.audit.redoAt, latest)
	if err != nil {
		return false, false, err
	}
	if c.sealed {
		return false, false, nil
	}
	// A hash cannot be compared as a vector. Use the audit judgement for a verdict instead.
	if votes, err := w.redoVotesByVerdict(o); err != nil {
		return true, false, err
	} else if votes {
		o.audit.redoVotes = true
		d, _, err := w.chain.judgeRead("get-commit", w.redoVerdictKey(o.id))
		if err != nil {
			return true, false, err
		}
		if obj(d["commit"]) != nil {
			o.audit.redoVector = true
		}
		return true, true, nil
	}
	key := w.redoKey(o.id)
	d, _, err := w.chain.judgeRead("get-commit", key)
	if err != nil {
		return true, false, err
	}
	if obj(d["commit"]) != nil {
		o.audit.redoVector = true
		return true, true, nil
	}
	pm, why, err := judgeQuestion(o.id, o.primary, o.reveal, func() (object, error) { return w.chain.judgeCommitFields(o.id + "__" + o.primary) })
	if err != nil {
		return true, false, err
	}
	switch {
	case pm == judgeUnknown && why == "unreadable":
		return true, false, errors.New("the primary's commitment is unreadable")
	case pm != judgeTrue:
		fmt.Printf("[judge] %s redo jury of %s: the revealed prompt does not open the primary's commitment (%s): not re-executed\n",
			w.chain.ID, o.id, why)
		return true, true, nil
	}
	primary, why, err := w.redoPrimaryModel(o)
	if err != nil {
		return true, false, err
	}
	if why != "" {
		fmt.Printf("[judge] %s redo jury of %s: %s: not re-executed\n", w.chain.ID, o.id, why)
		return true, true, nil
	}
	if ok, why := w.workServes(); !ok {
		return true, false, errors.New(why)
	}
	prompt, _ := o.reveal["prompt"].(string)
	req := w.relayGet("req", o.id+"__"+o.primary)
	limit, err := wire.OutputCap(req)
	if req == nil || err != nil {
		return true, false, errors.New("the request's output cap is unreadable")
	}
	if search, cap := w.searchOf(o, req, &limit); cap == nil {
		return true, false, errors.New("the request is unreadable")
	} else if search != nil {
		fmt.Printf("[judge] %s redo jury of %s: the answer was made with a web search: not re-executed\n", w.chain.ID, o.id)
		return true, true, nil
	}
	// One generation on the work engine, which can outlast a sealed jury's reveal phase: it runs beside the sealed
	// duties (whileEngine).
	var vec string
	w.whileEngine(func() {
		var answer string
		if answer, _, _, err = w.engine.reference.Generate(prompt, limit, 0); err == nil {
			vec, err = w.engine.reference.Embedding(answer)
		}
	})
	if err != nil {
		return true, false, err
	}
	if mine, theirs := redoDimension(vec), redoDimension(primary); mine != theirs {
		fmt.Printf("[judge] %s redo jury of %s: a vector of %d components against the primary's %d: not anchored\n",
			w.chain.ID, o.id, mine, theirs)
		return true, true, nil
	}
	flags := w.redoModelFlags()
	flags = append(flags, presence.CommitKitFlags(w.kit)...)
	status, detail := w.chain.anchorCommit([]string{key, vec, vec, "redo"}, flags)
	switch status {
	case "anchored", "already-set":
		fmt.Printf("[judge] %s redo jury of %s: re-executed, vector anchored (%s)\n", w.chain.ID, o.id, status)
		o.audit.redoVector = true
		return true, true, nil
	}
	if status == "refused" {
		w.ledger.refusal(o.id, detail)
	}
	if judgeVoteRefused(status, detail) {
		w.ledger.tally.refused(o.id, "redo")
	}
	return true, false, fmt.Errorf("redo commit %s: %s", status, detail)
}

func (w *judgeWorker) redoVerdictKey(id string) string { return id + "__redo__verdict__" + w.chain.ID }

// Use the primary's commitment to determine how this redo jury votes.
func (w *judgeWorker) redoVotesByVerdict(o judgeObservation) (bool, error) {
	d, absent, err := w.chain.judgeRead("get-commit", o.id+"__"+o.primary)
	if err != nil {
		return false, err
	}
	c := obj(d["commit"])
	if absent || c == nil {
		return false, errors.New("the primary's commit is unreadable")
	}
	for _, n := range []string{"result_commit", "resultCommit", "result"} {
		if s, ok := c[n].(string); ok {
			return jobstypes.IsAnswerHash(strings.TrimSpace(s)), nil
		}
	}
	return false, nil
}

// Post the judgement under the redo seat's own key.
func (w *judgeWorker) postRedoVerdict(o judgeObservation, vote judgeTruth) {
	if !o.audit.onRedo || !o.audit.redoVotes || o.audit.redoVector {
		return
	}
	v, err := judgeCommit(vote)
	if err != nil {
		return
	}
	flags := append(w.modelFlags(), presence.CommitKitFlags(w.kit)...)
	status, detail := w.chain.anchorCommit([]string{w.redoVerdictKey(o.id), v, v, "verdict"}, flags)
	switch status {
	case "anchored", "already-set":
		o.audit.redoVector = true
		w.ledger.tally.posted(o.id, vote)
		fmt.Printf("[judge] %s redo jury of %s: verdict=%s %s\n", w.chain.ID, o.id, v, status)
		if w.options.adjudicate && !o.audit.redoAdjudicated {
			state, detail := w.chain.judgeAdjudicate(o.id)
			fmt.Printf("[judge] %s adjudicate-dispute %s: %s %s\n", w.chain.ID, o.id, state, sealedClip(detail, 200))
			o.audit.redoAdjudicated = state == "ok"
		}
		return
	}
	if status == "refused" {
		w.ledger.refusal(o.id, detail)
	}
	if judgeVoteRefused(status, detail) {
		w.ledger.tally.refused(o.id, "redo")
	}
	fmt.Printf("[judge] %s redo verdict %s for %s: %s\n", w.chain.ID, status, o.id, detail)
}

// Bind the redo to the work model and weights used by the primary.
func (w *judgeWorker) redoModelFlags() []string {
	model := strings.TrimSpace(os.Getenv("DENDRA_MODEL_ID"))
	if model == "" {
		return nil
	}
	f := []string{"--model-id", model}
	if h := w.serving.work.weights(func() string { return w.engine.reference.Weights(model) }); h != "" {
		f = append(f, "--weights-hash", h)
	}
	return append(f, commitConfigFlags(w.serving.work.verdict.ConfigHash)...)
}

// redoStep can defer an open redo without blocking an audit of the same job.
func (w *judgeWorker) redoStep(o judgeObservation) (open, waits bool) {
	if !o.audit.onRedo {
		return false, false
	}
	if !o.audit.redoSettled {
		open, settled, err := w.redoInTheOpen(o)
		if err != nil {
			// Whether the jury is open may not be read yet: the seat is tried again, and an audit seat judged.
			fmt.Printf("[judge] %s redo jury of %s: %v\n", w.chain.ID, o.id, err)
			return true, true
		}
		if !open {
			return false, false
		}
		if !settled {
			return true, true
		}
		o.audit.redoSettled = true
	}
	if w.options.adjudicate && o.audit.redoVector && !o.audit.redoAdjudicated {
		state, detail := w.chain.judgeAdjudicate(o.id)
		fmt.Printf("[judge] %s adjudicate-dispute %s: %s %s\n", w.chain.ID, o.id, state, sealedClip(detail, 200))
		if state != "ok" {
			return true, true
		}
		o.audit.redoAdjudicated = true
	}
	return true, false
}

func (w *judgeWorker) finishRedoOnly(o judgeObservation) {
	w.ledger.answered(o.id)
	o.audit.done = true
	o.audit.vote = judgeUnknown
}

// Compare vectors only for matching models and declared weights. A mismatch could wrongly slash the primary.
func (w *judgeWorker) redoPrimaryModel(o judgeObservation) (vector, why string, err error) {
	d, absent, err := w.chain.judgeRead("get-commit", o.id+"__"+o.primary)
	if err != nil {
		return "", "", err
	}
	c := obj(d["commit"])
	if absent || c == nil {
		return "", "", errors.New("the primary's commit is unreadable")
	}
	field := func(names ...string) string {
		for _, n := range names {
			if s, ok := c[n].(string); ok {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	mine := strings.TrimSpace(os.Getenv("DENDRA_MODEL_ID"))
	switch theirs := field("model_id", "modelId"); {
	case theirs == "":
		return "", "the primary declared no work model", nil
	case theirs != mine:
		return "", fmt.Sprintf("the primary's work model is %q, this juror's %q", theirs, mine), nil
	}
	if h := field("weights_hash", "weightsHash"); h != "" && w.engine.reference.Weights(mine) != h {
		return "", "the primary's model weights are not this juror's", nil
	}
	return field("result_commit", "resultCommit", "result"), "", nil
}

// redoDimension is the number of components of a comma-separated vector.
func redoDimension(v string) int {
	n := 0
	for _, part := range strings.Split(v, ",") {
		if strings.TrimSpace(part) != "" {
			n++
		}
	}
	return n
}
