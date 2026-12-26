package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	enginepkg "github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/engine"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/kit"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/relay"
)

type judgeOptions struct {
	model                string
	passes, grace, epoch int
	pause, abandon       time.Duration
	adjudicate           bool
}

type judgeAudit struct {
	// seat: the state of the job's seats for the judging loop (judgeSeatsState), from this judge's last answer on
	// each jury, the audit jury's first (juries); settled: that answer is definite while the job is disputed;
	// seatsAt: when the answers that are not are read again (judgeWorker.watchSeats).
	seat                     string
	juries                   [2]string
	settled                  [2]bool
	seatsAt                  time.Time
	first, next              time.Time
	misses, tries            int
	done, absentSaid, agreed bool
	// screened: the audit reached instruction-in-data; no later attempt of this process
	// turns it into a vote, the rule of judge_worker.py::AGREED_REFS_STAGES.
	screened bool
	// split stays set if the readings leave the memo, so this audit cannot draw new references.
	split bool
	vote  judgeTruth
	// The juries this judge sits on for the job: the audit jury (an unreadable seat counts as one, the
	// chain refusing a verdict from a seat it does not hold) and the redo jury, which votes only sealed here.
	onAudit, onRedo bool
	// The anchoring heights of those seats (0: not read), which place each jury's clock.
	auditAt, redoAt int64
	// redoSettled: nothing more is owed on this seat of an open redo jury (judge_redo.go); redoVector: its answer
	// is on the chain (its vector, or since G154 its redo verdict); redoAdjudicated: the adjudication it asked for
	// was included. redoVotes: the open redo jury votes by verdict (G154: the primary anchored an embedding hash),
	// with the judgement of the audit, under `<job>__redo__verdict__<juror>`.
	redoSettled, redoVector, redoAdjudicated, redoVotes bool
	// redoPending: the vote judged for such a seat and not yet on the chain, posted again by a later pass.
	redoPending judgeTruth
	// An abstention still to seal on the sealed juries of the job (judge_sealed.go::noteAbstention), and whether it is
	// final (sealed at once) or retried (sealed in the last share of the commit phase).
	abstainPending, abstainFinal bool
}

type judgeWorker struct {
	chain                                     chain
	relay, dir, model, source, weights, trace string
	weightsAt                                 time.Time
	kit                                       *uint64
	sk                                        []byte
	options                                   judgeOptions
	config                                    judgeConfig
	memo                                      judgeMemo
	engine                                    judgeEngine
	ledger                                    judgeLedger
	audits                                    map[string]*judgeAudit
	sealed                                    sealedState
	serving                                   judgeServing    // the serve gate's verdicts (serve_gate.go)
	walks                                     *jobwalk.Shared // the job listing shared with the reveal worker; nil walks alone
	// JudgeSeats (judge_chain.go::judgeWorker.listJobs): not asked before seatsOff, after it answered that it is not
	// known; seatsCause is the last cause printed for not using it, "" once it answers.
	seatsOff   time.Time
	seatsCause string
	listed     time.Time // when the dispute list was last asked for (relist)
	// unproven: the engine has not answered since the start; it is tried again from probeAt (prove).
	unproven   bool
	probeAt    time.Time
	stopCounts func() // ends the writer of the stage counts (judgeTally.keep)
}

type judgeUsageError string

func (e judgeUsageError) Error() string { return string(e) }

func openJudge(id, relay, dir string, options judgeOptions) (*judgeWorker, error) {
	public, err := judgeSecurityFlag(os.Getenv("DENDRA_PUBLIC"))
	if err != nil {
		return nil, err
	}
	plain := os.Getenv("DENDRA_JUDGE_TRACE_PLAIN") == "1"
	if public && plain {
		return nil, judgeUsageError("public exposure forbids plaintext judge traces")
	}
	if err := judgeBackendRefusal(); err != nil {
		return nil, err
	}
	if _, err := judgeAmbiguityVoteSetting(); err != nil {
		return nil, err
	}
	e, err := newJudgeEngine()
	if err != nil {
		return nil, err
	}
	c, sk, err := openJudgeIdentity(id, dir)
	if err != nil {
		return nil, err
	}
	w := &judgeWorker{chain: c, sk: sk, relay: strings.TrimRight(relay, "/"), dir: dir, options: options,
		engine: e, audits: map[string]*judgeAudit{}, kit: kit.Version(env("DENDRA_KIT_VERSION_FILE", kit.VersionFile))}
	w.serving = newJudgeServing()
	if err := w.start(plain); err != nil {
		clear(sk)
		return nil, err
	}
	w.stopCounts = w.ledger.tally.keep()
	return w, nil
}

// close writes the last stage counts and forgets the encryption key.
func (w *judgeWorker) close() {
	w.stopCounts()
	clear(w.sk)
}

func judgeSecurityFlag(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true, nil
	case "", "0", "false", "no", "off":
		return false, nil
	default:
		return false, judgeUsageError("unrecognized DENDRA_PUBLIC setting")
	}
}

// judgeBackendRefusal refuses the judge backends this port does not carry (the NLI stack needs a native runtime).
func judgeBackendRefusal() error {
	if os.Getenv("DENDRA_JUDGE_BACKEND") == "nli" {
		return errors.New("the native worker requires the Ollama judge backend")
	}
	return nil
}

// judgeAmbiguityVoteSetting reads DENDRA_JUDGE_ABSTAIN_VOTE (judge_worker.py::ABSTAIN_VOTE): unset, empty or 1 lets the judge
// vote on a positively detected ambiguity, 0 abstains. Any other value is refused: the mainnet compose transmits the
// .env as written, and "true" read as not 1 would switch the vote off in silence. openJudge refuses it at startup;
// Python reads such a value as 0, a difference on a value the kit never writes.
func judgeAmbiguityVoteSetting() (bool, error) {
	switch os.Getenv("DENDRA_JUDGE_ABSTAIN_VOTE") {
	case "", "1":
		return true, nil
	case "0":
		return false, nil
	}
	return false, judgeUsageError("DENDRA_JUDGE_ABSTAIN_VOTE must be empty, 0 or 1")
}

// judgeConfigFromEnv reads the decision switches of judge_worker.py from the environment. The divergence guard
// (A12) is armed only by the exact value 1: absent, empty or any other value holds every invalid vote of this judge,
// from whatever stage or policy (judgeDivergence, missing, send) and from whatever an earlier release left
// (sealedBox, sealedStepOne, sealHeldVote, redoFromAuditOnChain).
func judgeConfigFromEnv() judgeConfig {
	cfg := defaultJudgeConfig()
	cfg.twoStage = env("DENDRA_TWOSTAGE", "1") != "0"
	cfg.relevance = env("DENDRA_JUDGE_RELEVANCE", "1") != "0"
	cfg.selfConsist = env("DENDRA_JUDGE_SELFCONSIST", "1") != "0"
	cfg.multiOK = env("DENDRA_JUDGE_MULTIOK", "1") != "0"
	cfg.ambiguityVote, _ = judgeAmbiguityVoteSetting()
	cfg.divergenceArmed = os.Getenv("DENDRA_JUDGE_DIVERGENCE_SLASH") == "1"
	cfg.genRetries = max(1, intEnv("DENDRA_JUDGE_GEN_RETRIES", 3))
	cfg.genDelay = judgeDuration(judgeFloat("DENDRA_JUDGE_GEN_DELAY", 2))
	cfg.temperature = judgeFloat("DENDRA_JUDGE_SC_TEMP", 0.7)
	cfg.segmentMax = max(1, intEnv("DENDRA_JUDGE_SEGMENT_MAX", cfg.segmentMax))
	cfg.segmentMinWords = max(1, intEnv("DENDRA_JUDGE_SEGMENT_MIN_WORDS", cfg.segmentMinWords))
	cfg.multiOKSamples = max(1, intEnv("DENDRA_JUDGE_MULTIOK_SAMPLES", cfg.multiOKSamples))
	return cfg
}

func (w *judgeWorker) start(plain bool) error {
	w.config = judgeConfigFromEnv()
	w.unproven = true
	var err error
	w.model, w.source, err = w.chain.judgeModel(w.options.model)
	if err != nil {
		return err
	}
	w.engine.model = w.model
	w.trace = os.Getenv("DENDRA_JUDGE_TRACE")
	if w.trace == "1" {
		w.trace = filepath.Join(w.dir, "judge-trace-"+w.chain.ID+".jsonl")
	}
	w.ledger = newJudgeLedger(w.model, w.source, plain)
	w.ledger.tally = openJudgeTally(filepath.Join(w.dir, "judge-stages-"+w.chain.ID+".json"), w.chain.ChainID, time.Now())
	w.ledger.flush(true)
	return nil
}

func judgeDuration(seconds float64) time.Duration {
	return time.Duration(min(max(seconds, 0), float64(math.MaxInt64/time.Second)) * float64(time.Second))
}

// modelFlags are the model flags of a verdict: the judge model, and the SHA-256 of its weights blob on the
// engine that judges, the one the serve gate checked (serve_gate.go::serving.weights); without a gate, the one
// internal/engine::ReadWeights read, again every five minutes while it is not found.
func (w *judgeWorker) modelFlags() []string {
	if w.weights == "" && (w.weightsAt.IsZero() || time.Since(w.weightsAt) >= 5*time.Minute) {
		w.weightsAt = time.Now()
		if state, d, _ := enginepkg.ReadWeights(w.engine.endpoint, w.model); state == enginepkg.WeightsFound {
			w.weights = d
		}
	}
	f := []string{"--model-id", w.model}
	if h := w.serving.judge.weights(func() string { return w.weights }); h != "" {
		f = append(f, "--weights-hash", h)
	}
	return append(f, commitConfigFlags(w.serving.judge.verdict.ConfigHash)...)
}

func (w *judgeWorker) verdictKey(id string) string { return id + "__verdict__" + w.chain.ID }

func (w *judgeWorker) relayGet(kind, key string) object {
	d, _ := relay.ReadItem(w.relay, kind, key)
	return d
}

type judgeObservation struct {
	judgeJob
	audit    *judgeAudit
	reveal   object
	readable bool
	now      time.Time
}

func (w *judgeWorker) pass() error { return w.passWhile(w.judgeServes()) }

// passWhile is one pass. A judge that cannot judge now (its serve gate refuses, or its engine has not answered since
// the start) still answers its seats, without an engine call.
func (w *judgeWorker) passWhile(serves bool) error {
	jobs, err := w.listJobs()
	if err != nil {
		if dErr := w.sealedKeep(); dErr != nil {
			return errors.Join(err, dErr)
		}
		return err
	}
	defer func() { w.closeCounts(jobs) }()
	var down error
	if serves && w.unproven {
		jobs, down = w.prove(jobs)
	}
	if !serves || w.unproven {
		jobs = w.holdSeats(jobs)
		w.ledger.flush(false)
		return errors.Join(down, w.sealedDuties(jobs))
	}
	defer func() {
		w.engine.afterPass()
		w.ledger.flush(false)
	}()
	w.ledger.closeOutside(jobs)
	var observed, slow []judgeObservation
	seen, missing := map[string]int{}, map[string]int{}
	// One relay read per job observed, each of which may wait for the relay: the sealed duties run between them when
	// due (consensus review R5).
	endReads := w.sealedPass(jobs)
	for _, job := range jobs {
		a := w.auditOf(job)
		if a == nil {
			continue
		}
		w.sealedTickDue(time.Now())
		now := time.Now()
		w.watchSeats(judgeObservation{judgeJob: job, audit: a}, now)
		if a.done || now.Before(a.next) {
			continue
		}
		seat := a.seat
		w.ledger.seat(job.id, seat)
		if seat == "not-seated" {
			a.done = true
			continue
		}
		if seat == "no-jury" {
			w.retry(a)
			continue
		}
		if a.first.IsZero() {
			a.first = now
		}
		envelope, status := relay.ReadItem(w.relay, "reveal", job.id+"__"+w.chain.ID+"__"+job.primary)
		rev := obj(judgeOpenReveal(w.sk, envelope))
		_, readable := rev["prompt"]
		if !readable && a.vote == judgeUnknown && !a.redoVector {
			a.vote = a.redoPending // the vote already reached on the same answer
		}
		if !readable && a.vote != judgeUnknown {
			slow = append(slow, judgeObservation{judgeJob: job, audit: a, now: now})
			continue
		}
		if !readable && status != 404 {
			// A failed read cannot establish absence, even under the two-stage policy.
			o := judgeObservation{judgeJob: job, audit: a}
			if w.ledger.abstain(job.id, "relay-unreadable") {
				w.writeTrace(o, judgeResult{Stage: "relay-unreadable"})
				fmt.Printf("[judge] %s: the reveal for %s could not be read, retrying on the next pass\n", w.chain.ID, job.id)
			}
			w.noteAbstention(o, "relay-unreadable", false)
			continue
		}
		if readable {
			seen[job.primary]++
		} else {
			missing[job.primary]++
		}
		observed = append(observed, judgeObservation{job, a, rev, readable, now})
	}
	jobs = w.sealed.jobs
	endReads()
	markers, err := w.markerRollout(observed)
	if err != nil {
		return errors.Join(err, w.sealedDuties(jobs))
	}
	for _, o := range observed {
		if o.readable {
			o.audit.absentSaid = false
			o.audit.misses = 0
			o.audit.next = time.Time{}
			slow = append(slow, o)
			continue
		}
		w.missing(o, markers, seen, missing)
	}
	slices.SortStableFunc(slow, func(a, b judgeObservation) int {
		if (a.height > 0) != (b.height > 0) {
			if a.height > 0 {
				return -1
			}
			return 1
		}
		if a.height < b.height {
			return -1
		}
		if a.height > b.height {
			return 1
		}
		return 0
	})
	jobs = w.judgeEach(slow, jobs, w.judge)
	return w.sealedDuties(jobs)
}

// auditOf is what this judge knows of a job, nil when the job is not one it may judge.
func (w *judgeWorker) auditOf(job judgeJob) *judgeAudit {
	if !job.disputed || job.primary == w.chain.ID || !judgeJobID.MatchString(job.id) {
		return nil
	}
	a := w.audits[job.id]
	if a == nil {
		a = &judgeAudit{}
		w.audits[job.id] = a
	}
	return a
}

// prove asks the engine for an answer before the first judgement, and again every judgeSeatRecheckMax until one comes.
// The seats of the jobs are answered meanwhile. It returns the job list as it is known at the end.
func (w *judgeWorker) prove(jobs []judgeJob) ([]judgeJob, error) {
	if time.Now().Before(w.probeAt) {
		return jobs, nil
	}
	defer w.sealedPass(jobs)()
	var err error
	w.whileEngine(func() { err = w.engine.probe() })
	w.probeAt = time.Now().Add(judgeSeatRecheckMax)
	w.unproven = err != nil
	if err == nil {
		w.modelFlags() // the first read of the weights the verdicts name
	} else {
		err = fmt.Errorf("the judge's engine gave no answer (%w), so nothing is judged and the seats are sealed as abstentions in time. "+
			"The engine is tried again in %s: check that it runs and holds the model", err, judgeSeatRecheckMax)
	}
	return w.sealed.jobs, err
}

// holdSeats is the pass of a judge that cannot judge now. It finds its seats as any pass does, and a seat without a vote
// holds an abstention sealed in the last share of its commit phase, unless the judge can judge again before.
func (w *judgeWorker) holdSeats(jobs []judgeJob) []judgeJob {
	const stage = "judge-not-served"
	defer w.sealedPass(jobs)()
	for _, job := range jobs {
		a := w.auditOf(job)
		if a == nil {
			continue
		}
		w.sealedTickDue(time.Now())
		o := judgeObservation{judgeJob: job, audit: a}
		w.watchSeats(o, time.Now())
		if !a.abstainPending || a.abstainFinal || a.vote != judgeUnknown || w.ledger.pending[job.id] == stage {
			continue
		}
		if w.ledger.abstain(job.id, stage) {
			fmt.Printf("[judge] %s: %s waits: %s\n", w.chain.ID, job.id, judgeReason(stage))
		}
		w.noteAbstention(o, stage, false)
	}
	w.sealedAbstentions(w.sealed.jobs)
	return w.sealed.jobs
}

// waitForModel waits for the judge's model on its engine (judgeseat.WaitModel), which can take the time of a download,
// and answers the judge's seats meanwhile.
func (w *judgeWorker) waitForModel(endpoint string, alive func() bool, sleep func(time.Duration), log func(string)) {
	judgeseat.WaitModel(endpoint, w.model, w.chain.ID, alive, func(d time.Duration) {
		if err := w.passWhile(false); err != nil {
			fmt.Fprintln(os.Stderr, "judge pass:", err)
		}
		sleep(d)
	}, log)
}

// judgeEach judges the observations of a pass, and looks at the abstentions waiting on sealed juries before each
// judgement and after the last: a judgement can take longer than the late seal's margin (sealedAbstainMargin). The
// engine calls of a judgement run beside the sealed duties of the pass (whileEngine). It returns the job list as it is
// known at the end (relist).
func (w *judgeWorker) judgeEach(slow []judgeObservation, jobs []judgeJob, judge func(judgeObservation)) []judgeJob {
	defer w.sealedPass(jobs)()
	for _, o := range slow {
		w.sealedAbstentions(w.sealed.jobs)
		judge(o)
	}
	w.sealedAbstentions(w.sealed.jobs)
	return w.sealed.jobs
}

func (w *judgeWorker) retry(a *judgeAudit) {
	a.tries++
	limit := 30 * time.Minute
	if a.split {
		// A split can still become a valid vote before the sealed abstention is due.
		limit = judgeSeatRecheckMax
	}
	a.next = time.Now().Add(judgeBackoff(w.options.pause, limit, a.tries-1))
}

func judgeBackoff(base, cap time.Duration, exponent int) time.Duration {
	factor := time.Duration(1) << min(20, max(0, exponent))
	if base > cap/factor {
		return cap
	}
	return min(cap, base*factor)
}

// judgeSeatRecheckMax bounds the delay between two reads of a seat that is not definite (judgeSeatRecheck): a tenth
// of a sealed jury's commit phase at the mainnet (verdict_commit_blocks, 120 blocks at 5 s in
// dendra/onchain-staging/mainnet-genesis-table.json), so that a seat found late still leaves most of that phase to
// seal in. It also caps retries after a reference split (judgeWorker.retry).
const judgeSeatRecheckMax = time.Minute

// judgeSeatRecheck is the delay between two reads of a seat that is not definite: the retry pause, not grown, and
// never above judgeSeatRecheckMax.
func judgeSeatRecheck(pause time.Duration) time.Duration {
	return min(max(pause, 0), judgeSeatRecheckMax)
}

// watchSeats reads this judge's seats on a disputed job's two juries, then, while the job is disputed, reads again
// every judgeSeatRecheck those whose answer is not definite, whatever the job's own retry delay and even once it is
// done. A jury may be anchored after the first read (a redo jury by a dispute after the audit lottery, an audit jury
// by a lottery deferred past a human dispute), and a sealed audit jury may draw this judge in a replacement round
// until its clock is final (auditGainsSeats). A seat placed then, with its anchoring height, opens the job again and
// takes at once the verdict the judge fixed on the other jury (sealHeldVote): its seal is due within that jury's
// commit phase. A placed seat left without a record (no such verdict, the first seat of a job) holds a retried
// abstention: `ABSTAIN` late in its commit phase, unless a verdict comes first (consensus review R4). Definite: a placed seat (a judge replaced as mute leaves for good, closeCommitPhase excludes the
// retired from later draws), a redo jury that does not hold the judge (it has no replacement round), an audit jury
// that does not and cannot.
func (w *judgeWorker) watchSeats(o judgeObservation, now time.Time) {
	a := o.audit
	if (a.settled[0] && a.settled[1]) || now.Before(a.seatsAt) {
		return
	}
	a.seatsAt = now.Add(judgeSeatRecheck(w.options.pause))
	first, placed := a.juries == [2]string{}, false
	for i, redo := range []bool{false, true} {
		if a.settled[i] {
			continue
		}
		state, at := w.chain.judgeSeatOn(o.id, redo)
		on, held := &a.onAudit, &a.auditAt
		if redo {
			on, held = &a.onRedo, &a.redoAt
		}
		seated := state == "seated" && at != 0
		placed = placed || seated
		// An unreadable audit seat is tried as it always was; an unreadable redo seat is not one.
		*on = state == "seated" || (!redo && state == "unknown")
		*held = 0
		if seated {
			*held = at
		}
		a.juries[i] = state
		a.settled[i] = seated || (state == "not-seated" && (redo || !w.auditGainsSeats(o.id, at)))
	}
	a.seat = judgeSeatsState(a.juries[0], a.juries[1])
	if placed && !first {
		a.done, a.next, a.tries = false, time.Time{}, 0
	}
	if placed {
		w.sealHeldVote(o)
		// A seat still without a record waits for a verdict a later pass may find, and the pass under way may be held
		// by a long judgement of another job: until then it holds a retried abstention, sealed `ABSTAIN` in the last
		// share of its commit phase (sealedAbstentions) unless a verdict takes the seat first.
		if w.sealedBare(o) {
			w.noteAbstention(o, "seat-placed", false)
		}
	}
}

func (w *judgeWorker) already(id string, a *judgeAudit) bool {
	d, _, _ := w.chain.judgeRead("get-commit", w.verdictKey(id))
	commit := obj(d["commit"])
	if commit == nil {
		return false
	}
	switch text(commit["result_commit"]) {
	case "0":
		w.ledger.tally.posted(id, judgeFalse)
	case "1":
		w.ledger.tally.posted(id, judgeTrue)
	}
	w.ledger.already(id)
	a.done = true
	a.vote = judgeUnknown
	return true
}

// redoFromAuditOnChain settles this judge's seat on an open redo jury that votes by verdict (G154) when its open
// audit verdict on the same job is already on the chain and no vote is held in memory: an audit verdict posted
// before the redo seat was placed, or before a restart. It posts the vote of that audit verdict, read on the chain,
// as a sealed redo jury seals the same vote as the audit (judge_sealed.go::sendSealedVote); until the redo verdict
// is on the chain the job stays open. An audit verdict that reads as neither "0" nor "1" posts nothing. Neither does a
// "0" while the divergence guard is not armed (an earlier release posted it): the redo seat then gives no verdict.
func (w *judgeWorker) redoFromAuditOnChain(o judgeObservation) {
	if !o.audit.onRedo || !o.audit.redoVotes || o.audit.redoVector {
		return
	}
	d, _, _ := w.chain.judgeRead("get-commit", w.verdictKey(o.id))
	vote := judgeUnknown
	switch text(obj(d["commit"])["result_commit"]) {
	case "0":
		if !w.config.divergenceArmed {
			fmt.Printf("[judge] %s redo jury of %s: the invalid audit verdict is not repeated: %s\n", w.chain.ID, o.id, judgeReason("divergence-held"))
			return
		}
		vote = judgeFalse
	case "1":
		vote = judgeTrue
	}
	if vote != judgeUnknown {
		w.postRedoVerdict(o, vote)
	}
	if !o.audit.redoVector {
		o.audit.done = false
		w.retry(o.audit)
	}
}

func (w *judgeWorker) send(o judgeObservation, vote judgeTruth, missing bool) {
	// The boundary of the divergence guard: unarmed, an invalid vote goes no further, whichever path brought it here.
	if vote == judgeFalse && !w.config.divergenceArmed {
		o.audit.vote = judgeUnknown
		w.abstain(o, "divergence-held", judgeReason("divergence-held"), false)
		return
	}
	// On a sealed jury the verdict is fixed on disk and sealed (judge_sealed.go); only an audit jury in the
	// open still takes it by create-commit.
	open, err := w.sendSealed(o, vote)
	if err != nil {
		if !missing {
			w.retry(o.audit)
		}
		fmt.Printf("[judge] %s sealed verdict for %s: %v\n", w.chain.ID, o.id, err)
		return
	}
	// G154: the same vote on this judge's seat of an open redo jury that votes by verdict. Until it is on the
	// chain the job is not done: judge posts it again at a later pass (redoPending).
	if o.audit.onRedo && o.audit.redoVotes && !o.audit.redoVector {
		o.audit.redoPending = vote
		w.postRedoVerdict(o, vote)
		if !o.audit.redoVector && !open {
			w.retry(o.audit)
			return
		}
	}
	if !open {
		w.ledger.answered(o.id)
		o.audit.done = true
		o.audit.vote = judgeUnknown
		return
	}
	status, detail := w.postVerdict(o.id, vote)
	switch status {
	case "anchored":
		v, _ := judgeCommit(vote)
		w.ledger.anchored[v]++
		w.ledger.changed = true
		w.ledger.tally.posted(o.id, vote)
		w.ledger.answered(o.id)
		o.audit.done = true
		o.audit.vote = judgeUnknown
		if missing {
			w.writeTrace(o, judgeResult{Verdict: vote, Stage: "no-reveal"})
		}
		fmt.Printf("[judge] %s verdict=%s anchored for %s\n", w.chain.ID, v, o.id)
		if w.options.adjudicate {
			state, detail := w.chain.judgeAdjudicate(o.id)
			fmt.Printf("[judge] %s adjudicate-dispute %s: %s %s\n", w.chain.ID, o.id, state, detail)
		}
	case "already-set":
		w.ledger.tally.posted(o.id, vote)
		w.ledger.already(o.id)
		o.audit.done = true
		o.audit.vote = judgeUnknown
	default:
		if !missing {
			w.retry(o.audit)
		}
		if status == "refused" {
			w.ledger.refusal(o.id, detail)
		}
		if judgeVoteRefused(status, detail) {
			w.ledger.tally.refused(o.id, "verdict")
		}
		fmt.Printf("[judge] %s verdict %s for %s: %s\n", w.chain.ID, status, o.id, detail)
	}
	// A redo verdict still owed keeps the job open, whatever became of the audit verdict.
	if o.audit.onRedo && o.audit.redoVotes && !o.audit.redoVector && o.audit.done {
		o.audit.done = false
		w.retry(o.audit)
	}
}

// judge moves this judge's seats on a disputed job: its open redo jury first (judge_redo.go), then its audit jury.
// A redo that still waits does not hold the audit seat back, whose seal has its own deadline; the job then stays
// open until the redo is settled.
func (w *judgeWorker) judge(o judgeObservation) {
	// G154: a redo verdict judged at an earlier pass and not yet on the chain is posted first; the audit seat of
	// the same job may already be done.
	if o.audit.onRedo && o.audit.redoVotes && !o.audit.redoVector && o.audit.redoPending != judgeUnknown {
		w.postRedoVerdict(o, o.audit.redoPending)
		if !o.audit.redoVector {
			w.retry(o.audit)
			return
		}
		if !o.audit.onAudit {
			w.finishRedoOnly(o)
			return
		}
	}
	open, waits := w.redoStep(o)
	if !open {
		w.judgeAudit(o)
		return
	}
	if !o.audit.onAudit {
		switch {
		case waits:
			w.retry(o.audit)
		case o.audit.redoVotes && !o.audit.redoVector:
			// G154: a seat on the open redo jury alone judges the answer as an audit seat does, and posts its verdict.
			w.judgeAudit(o)
		default:
			w.finishRedoOnly(o)
		}
		return
	}
	w.judgeAudit(o)
	if waits {
		o.audit.done = false
		if !o.audit.next.After(time.Now()) {
			w.retry(o.audit)
		}
	}
}

func (w *judgeWorker) judgeAudit(o judgeObservation) {
	if w.sealedHeld(o) {
		w.ledger.already(o.id)
		o.audit.done = true
		o.audit.vote = judgeUnknown
		return
	}
	if w.already(o.id, o.audit) {
		w.redoFromAuditOnChain(o)
		return
	}
	if o.audit.screened {
		w.abstain(o, "instruction-in-data", judgeReason("instruction-in-data"), false)
		return
	}
	if o.audit.vote != judgeUnknown {
		w.send(o, o.audit.vote, false)
		return
	}
	splitKey := [2]string{o.id, o.primary}
	if o.audit.split && w.memo.splits[splitKey] == nil {
		w.abstain(o, judgeSplitUnmatched, judgeReason(judgeSplitUnmatched), false)
		return
	}
	// The engine calls of a judgement (the model's load, then the judgement itself) run beside the sealed duties
	// (whileEngine); the load notes what it measured on a ledger of its own, taken in once it returns.
	ctx, done := w.boundJudgement(o)
	defer done()
	// Whatever made the seat wait before, a seat sealed from here without a verdict lacked the time of this judgement.
	w.ledger.tally.waits(o.id, errJudgeOutOfTime.stage)
	var load judgeLedger
	var err error
	w.whileEngine(func() { err = w.engine.beforeAudit(&load) })
	w.ledger.takeLoad(load)
	if err != nil && ctx.Err() != nil {
		w.outOfTime(o)
		return
	}
	if err != nil {
		w.abstain(o, judgeErrorStage(err), err.Error(), true)
		return
	}
	req := w.relayGet("req", o.id+"__"+o.primary)
	var limit *int
	if req != nil {
		value, found := req["max_out"]
		if !found || value != nil {
			if cap, err := pythonInt(value); err == nil {
				limit = &cap
			}
		}
	}
	cfg := w.config
	cfg.ambiguityVote = cfg.ambiguityVote && !o.audit.agreed
	cfg.search, limit = w.searchOf(o, req, limit)
	var r judgeResult
	started := time.Now()
	w.whileEngine(func() {
		r, err = w.memo.revealed(o.id, o.primary, w.model, o.reveal, limit, cfg, w.engine.calls(&w.chain))
	})
	o.audit.split = o.audit.split || r.Split
	if cutShort(ctx, r, err) {
		w.outOfTime(o)
		return
	}
	if err != nil {
		if judgeOOM(err.Error()) {
			w.engine.noteOOM(&w.ledger)
			if judgeErrorStage(err) != judgeSplitUnmatched {
				err = judgeHold{"memory-guard", "engine ran out of memory"}
			}
		}
		stage := judgeErrorStage(err)
		w.abstain(o, stage, err.Error(), judgeRetry(stage))
		return
	}
	o.reveal = judgeTraced(o.reveal)
	w.writeTrace(o, r)
	if r.Verdict == judgeUnknown {
		w.abstainOn(o, r)
		return
	}
	w.engine.telemetry.Add("audit", time.Since(started), 0, 0)
	o.audit.vote = r.Verdict
	w.ledger.tally.verdict(o.id, r.Verdict, r.Stage)
	w.ledger.answered(o.id)
	w.send(o, r.Verdict, false)
}

// outOfTime ends a judgement cut by its time bound. The abstention waits as a retried one does: it is sealed in the last
// share of the commit phase, and nothing is written for a seat whose phase is over. The job is done once every seat holds
// its vote or can hold none. Otherwise the clock ran ahead of the chain, or a seat with a later deadline was placed
// meanwhile, and a verdict can still come: the job is judged again.
func (w *judgeWorker) outOfTime(o judgeObservation) {
	end, why := errJudgeOutOfTime, errJudgeOutOfTime.why
	left, known := w.commitBlocksLeft(o)
	over := known && left <= 0
	if over {
		end, why = errJudgeCommitOver, errJudgeCommitOver.why
	}
	w.noteAbstention(o, end.stage, false)
	w.sealedAbstentions([]judgeJob{o.judgeJob})
	if over = over || w.sealedHeld(o); !over {
		why = "the judgement took the time set for it and a seat can still be sealed, so the job will be judged again"
	}
	if w.ledger.abstain(o.id, end.stage) {
		fmt.Printf("[judge] %s abstention on %s (stage %s): %s\n", w.chain.ID, o.id, end.stage, why)
	}
	if !over {
		o.audit.next = time.Now().Add(judgeSeatRecheck(w.options.pause))
		return
	}
	o.audit.done = true
	w.ledger.conclude(o.id)
}

// abstainOn abstains on a judgement that reached no verdict.
func (w *judgeWorker) abstainOn(o judgeObservation, r judgeResult) {
	switch r.Stage {
	case "sc-unreadable", "multiok-unreadable":
		o.audit.agreed = true
	case "instruction-in-data":
		o.audit.screened = true
	}
	w.abstain(o, r.Stage, judgeReason(r.Stage), judgeRetry(r.Stage))
}

func (w *judgeWorker) abstain(o judgeObservation, stage, reason string, retry bool) {
	if w.ledger.abstain(o.id, stage) {
		fmt.Printf("[judge] %s abstention on %s (stage %s): %s\n", w.chain.ID, o.id, stage, reason)
	}
	w.noteAbstention(o, stage, !retry)
	if retry {
		w.retry(o.audit)
	} else {
		o.audit.done = true
		w.ledger.conclude(o.id)
	}
}

func judgeRetry(s string) bool {
	switch s {
	case "judge-error", "gen-fail", "request-unreadable", "anchor-unreadable", "sc-unreadable", "multiok-unreadable", "legacy-unreadable", "prompt-unreadable", "memory-guard", "memory-settings", "judge-engine-unread",
		"coherence-unreadable", "relevance-unreadable", "context-unreadable":
		return true
	}
	// The stages of the hardening that a later attempt would only repeat are final for this process:
	// instruction-in-data, coherence-partial, over-cap, sc-split, multiok-unmatched, answer-mismatch, answer-unbound,
	// answer-hash-unread (the dendrad of this process does not change while it runs). So are the two held invalid
	// votes, coherence-held (the memo keeps that reading) and divergence-held.
	return false
}

func judgeReason(s string) string {
	switch s {
	case "prompt-mismatch":
		return "the revealed prompt differs from the anchored prompt"
	case "anchor-mismatch":
		return "the revealed answer differs from the anchored answer"
	case "anchor-shape":
		return "the answer and anchor embeddings differ in dimension"
	case "anchor-unreadable", "prompt-unreadable", "prompt-unverified":
		return "the commitment could not be verified"
	case "reveal-shape":
		return "the reveal has no usable prompt and answer"
	case "request-unreadable":
		return "the request output limit could not be read"
	case "relevance":
		return "the answer does not address the question"
	case "divergence-held":
		return "the divergence guard held the invalid vote"
	case "coherence-held":
		return "the answer read without its question looks like word salad, and the divergence guard held the invalid vote"
	case "search-unmatched":
		return "the answer differs from what the judge's model makes of the texts found"
	case "sc-diverge", "sc-unstable", "multiok":
		return "the answer could not be judged unambiguously"
	case "gen-fail":
		return "reference generation failed"
	case "instruction-in-data":
		return "the audited text addresses the grader, and such a text is not judged"
	case "coherence-partial":
		return "a segment of the answer reads as word salad while the whole reads coherent"
	case "coherence-unreadable", "relevance-unreadable":
		return "the judge model's reply was not one verdict word"
	case "over-cap":
		return "the answer is longer than the request's output cap allows"
	case "sc-split":
		return "the answer read the same as one reference and not the other"
	case "multiok-unmatched":
		return "the question admits several answers, and none of the judge's samples gives this one"
	case "answer-mismatch":
		return "the revealed answer does not open the answer digest the primary committed"
	case "answer-unbound":
		return "the commit carries no answer digest, which the kit floor now requires"
	case "judge-not-served":
		return "the judge's model cannot be served now, so the seat is sealed as an abstention near its deadline unless it can be judged before"
	case "answer-hash-unread":
		return "this juror's dendrad cannot read the answer hash the chain may carry"
	default:
		return "the judge could not reach a verdict"
	}
}

func (w *judgeWorker) missing(o judgeObservation, rollout bool, seen, missing map[string]int) {
	a := o.audit
	if a.screened {
		return
	}
	if a.split {
		w.abstain(o, "no-reveal", "the reveal is unavailable after the references split", true)
		return
	}
	a.misses++
	// The two settings that turn an absent reveal into an invalid vote act only with the divergence guard armed.
	armed := w.config.divergenceArmed
	if !armed || env("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "1") != "0" {
		if a.misses < w.options.grace {
			return
		}
		// An absent reveal is an abstention the judge tries again: on a sealed jury it is sealed `ABSTAIN` in the last
		// share of the commit phase unless the reveal comes first (judge_sealed.go::noteAbstention).
		w.noteAbstention(o, "no-reveal", false)
		if w.options.abandon != 0 && o.now.Sub(a.first) >= w.options.abandon {
			a.done = true
			w.ledger.conclude(o.id)
			return
		}
		a.next = o.now.Add(judgeBackoff(30*time.Second, 10*time.Minute, a.misses-w.options.grace))
		if armed && os.Getenv("DENDRA_JUDGE_TWOSTAGE_NOREVEAL") == "1" {
			var delivered int
			for primary, n := range seen {
				if primary != o.primary {
					delivered += n
				}
			}
			isolated := delivered >= 2 && missing[o.primary] > 0
			if !(rollout && w.markerState(o) == judgeFalse) && !isolated {
				if !a.absentSaid {
					fmt.Printf("[judge] %s two-stage abstention for %s: no attributable absence\n", w.chain.ID, o.id)
					a.absentSaid = true
				}
				return
			}
		} else {
			if !a.absentSaid {
				fmt.Printf("[judge] %s abstention for %s: reveal unreadable, will retry\n", w.chain.ID, o.id)
				w.writeTrace(o, judgeResult{Stage: "no-reveal"})
				a.absentSaid = true
			}
			return
		}
	}
	if !w.already(o.id, a) {
		w.ledger.tally.verdict(o.id, judgeFalse, "no-reveal")
		w.send(o, judgeFalse, true)
	}
}

func (w *judgeWorker) markerEpochs(o judgeObservation) [2]int {
	e := o.height / w.options.epoch
	if o.height < 0 && o.height%w.options.epoch != 0 {
		e--
	}
	return [2]int{e, e + 1}
}

func (w *judgeWorker) markerRollout(observed []judgeObservation) (bool, error) {
	if os.Getenv("DENDRA_JUDGE_TWOSTAGE_NOREVEAL") != "1" {
		return false, nil
	}
	checked := map[string]bool{}
	found := false
	for _, o := range observed {
		if o.readable || checked[o.primary] {
			continue
		}
		checked[o.primary] = true
		for _, e := range w.markerEpochs(o) {
			root, err := w.chain.judgeRoot(fmt.Sprintf("e%d__reveals__%s", e, o.primary))
			if err != nil {
				return false, err
			}
			if root != "" {
				found = true
				break
			}
		}
	}
	return found, nil
}

func (w *judgeWorker) markerState(o judgeObservation) judgeTruth {
	for _, e := range w.markerEpochs(o) {
		root, err := w.chain.judgeRoot(fmt.Sprintf("e%d__reveals__%s", e, o.primary))
		if err != nil {
			return judgeUnknown
		}
		if root == "" {
			continue
		}
		d := w.relayGet("reveal", fmt.Sprintf("markerlist__e%d__%s", e, o.primary))
		rows, ok := d["jobs"].([]any)
		if !ok {
			return judgeUnknown
		}
		jobs := make([]string, 0, len(rows))
		for _, row := range rows {
			s, ok := row.(string)
			if !ok {
				return judgeUnknown
			}
			jobs = append(jobs, s)
		}
		if !strings.EqualFold(root, judgeMarkerRoot(jobs)) {
			return judgeUnknown
		}
		if slices.Contains(jobs, o.id) {
			return judgeTrue
		}
	}
	return judgeFalse
}

func judgeMarkerRoot(jobs []string) string {
	slices.Sort(jobs)
	jobs = slices.Compact(jobs)
	var level [][32]byte
	for _, id := range jobs {
		level = append(level, sha256.Sum256([]byte("\x00dendra/revealmark/v1"+id)))
	}
	if len(level) == 0 {
		return ""
	}
	for len(level) > 1 {
		var next [][32]byte
		for i := 0; i < len(level); i += 2 {
			var input [65]byte
			input[0] = 1
			copy(input[1:33], level[i][:])
			copy(input[33:], level[min(i+1, len(level)-1)][:])
			next = append(next, sha256.Sum256(input[:]))
		}
		level = next
	}
	return fmt.Sprintf("%x", level[0])
}
