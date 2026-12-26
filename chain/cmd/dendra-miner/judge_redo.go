package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The redo jury in the open.
//
// A human dispute anchors a re-adjudication jury under `<job>__redo` (x/jobs/keeper/redo_committee.go). When
// `sealed_verdicts` was not armed at its anchor, on a chain from before G154 (jobs below 5), that jury does not
// vote: each juror re-executes the job and
// anchors the vector of its own answer under `<job>__redo__<juror>`, and AdjudicateDispute compares the primary's
// vector with the fresh stake majority (msg_server_adjudicate.go, cosineGE at semanticThresholdBps). Nothing
// concludes such a jury on its own before the dispute's deadline: the adjudication is a transaction anyone sends
// once the window has passed (judge --adjudicate sends it after the re-commit).
//
// The vector is computed as the primary computed its own (crypto.go::miner.handle): one generation of the prompt
// at the request's max_out on the work engine, then Embedding, with the work model's flags (loop.go::journalFlags,
// DENDRA_MODEL_ID). The prompt comes from the primary's reveal through the relay, which is not trusted: it is
// re-executed only when it opens the question commitment the primary anchored (judgeQuestion: the question alone,
// never the revealed answer, which the re-execution does not read), since a forged prompt
// would make an honest juror disagree with an honest primary; and only on a job whose primary declared the juror's
// own work model, its vector anchored only at the primary's dimension (redoPrimaryModel). The output cap is the one
// the relay serves, as for the audit judge's reference generations: nothing on the chain binds it (suite s7).
//
// G154: on a chain whose primary commits anchor the hash of their embedding (x/jobs/types/embedding_hash.go), none
// of this runs. The chain refuses the re-commit and computes no cosine; the open redo jury votes as the audit jury
// does, by `<job>__redo__verdict__<juror>`, "0" or "1", with the vote of the same judgement (postRedoVerdict), and
// AdjudicateDispute tallies it like a sealed jury (x/jobs/keeper/antievasion.go::juryTally).

func (w *judgeWorker) redoKey(id string) string { return id + "__redo__" + w.chain.ID }

// redoInTheOpen moves this judge's seat on a job's redo jury when that jury is in the open. open: it is (a sealed
// redo jury votes through judge_sealed.go). settled: nothing more is owed on that seat, its vector being on the
// chain or its reveal not opening the primary's commitment. An error is a read that failed: the seat is tried again.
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
	// G154: on a chain whose primary anchored the hash of its embedding, there is no vector to compare and the
	// re-commit is refused; the seat votes by verdict, with the judgement of the audit (judgeWorker.send posts it).
	// Nothing is re-executed here: the seat is settled once its verdict is on the chain.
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
	limit, err := pythonInt(req["max_out"])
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

// redoVotesByVerdict reports whether the primary's commit carries an embedding hash (G154,
// x/jobs/types/embedding_hash.go) rather than a vector: its form decides, as the chain's rule does
// (x/jobs/types/commit_result.go::ValidateCommitResult), so no version is read for it.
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

// postRedoVerdict posts this judge's verdict on its seat of an open redo jury that votes by verdict (G154), the vote
// its audit judgement gave, as a sealed redo jury seals the same vote as the audit (judge_sealed.go::sendSealedVote).
// The commit names the judge model, as an audit verdict does (x/jobs/keeper/job_models.go::commitModelAllowed).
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

// redoModelFlags are the flags of the primary's commit (loop.go::journalFlags): the work model it declares, and
// the SHA-256 of that model's weights on the work engine, the one the serve gate checked (without a gate, the one
// the engine names when it reads).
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

// redoStep is this judge's part on an open redo jury of a job, before its verdict: it re-executes, then, with
// --adjudicate, asks for the adjudication until one is included (the chain refuses it until the dispute window has
// passed and the fresh committee reaches its quorum; once the job is resolved it leaves the dispute list and no pass
// comes back). open: the judge sits on an open redo jury of the job (a sealed one votes through judge_sealed.go).
// waits: its part there is not done (a read that failed, a refused adjudication); judge schedules the retry, and
// judges an audit seat of the same job meanwhile.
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

// redoPrimaryModel reads the primary's commit: its vector, and why this juror's work would not compare with it. With
// the model registry off the redo draw takes jurors of any model (x/jobs/keeper/job_models.go::jobModelsAt), and the
// vectors of two models read as a divergence under cosineGE, which slashes the primary: the juror re-executes only a
// job whose primary declared the juror's own work model, and the same weights when the primary declared them.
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
