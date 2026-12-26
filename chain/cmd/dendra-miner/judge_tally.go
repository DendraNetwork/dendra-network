package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// judgeTally counts how this judge's audits end, by outcome and by stage, for the private telemetry
// (telemetry.JudgeStages). Nothing reads a count back to judge: what happens to an audit is noted once it is known,
// under a lock held for a few map writes, and the file is written on a goroutine of its own (keep).
//
// An audit is counted once, when the chain has resolved its job, from the vote this judge's seat holds: the counts
// never run ahead of a sealed vote. Until then its note stays in the file, so a judge that restarts goes on from it.
// The notes name their jobs, as the sealed votes beside them do (internal/sealbox), and never leave this machine: only
// counts are sent (snapshot).
type judgeTally struct {
	path, network string
	mu            sync.Mutex
	counts        telemetry.JudgeOutcomes
	audits        map[string]judgeTallyAudit
	ask           map[string]time.Time // when the chain may be asked again about a job missing from the list
	changed       chan struct{}
}

type judgeTallyAudit struct {
	At int64 `json:"at"`
	// Abstained is the stage of the last attempt without a verdict; Verdict ("valid" or "invalid") is the one the
	// judge reached, at Stage.
	Abstained string `json:"abstained,omitempty"`
	Verdict   string `json:"verdict,omitempty"`
	Stage     string `json:"stage,omitempty"`
	// Held is the vote of the judge's seat: "valid", "invalid" or "abstain". A judge on both juries of a job that
	// abstained on one and voted on the other holds the verdict.
	Held    string   `json:"held,omitempty"`
	Refused []string `json:"refused,omitempty"` // the stages where a vote was turned down
	Counted bool     `json:"counted,omitempty"`
}

type judgeTallyFile struct {
	Schema  int                        `json:"schema"`
	Network string                     `json:"network"`
	Counts  telemetry.JudgeOutcomes    `json:"counts"`
	Audits  map[string]judgeTallyAudit `json:"audits,omitempty"`
}

const (
	judgeTallySize = 1 << 20
	// Past this many audits, the oldest leaves the notes, one already counted first.
	judgeTallyJobs = 2048
	// How long the judge waits for the last write when it stops.
	judgeTallyLastWrite = 2 * time.Second
	// How long the chain is left alone about a job it did not call resolved.
	judgeTallyAskAgain = 10 * time.Minute
	// A node that is behind may not know a recent job. Past this age, an unknown job is one the chain has pruned.
	judgeTallyGone = 24 * time.Hour
)

// openJudgeTally takes up the counts kept in path. Without a file, or with one that does not read or belongs to another
// network, the counts start at zero from now, and say so in Since.
func openJudgeTally(path, network string, now time.Time) *judgeTally {
	t := &judgeTally{path: path, network: network, ask: map[string]time.Time{}, changed: make(chan struct{}, 1)}
	doc, err := readJudgeTally(path, network, now)
	if err != nil {
		doc = judgeTallyFile{Counts: telemetry.NewJudgeOutcomes(now)}
		t.changed <- struct{}{} // write down since when these counts run
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(os.Stderr, "[judge] the stage counts in %s start again from zero: %v. Judging is not affected and there is nothing to do.\n", path, err)
		}
	}
	t.counts, t.audits = doc.Counts, doc.Audits
	if t.audits == nil {
		t.audits = map[string]judgeTallyAudit{}
	}
	return t
}

func readJudgeTally(path, network string, now time.Time) (judgeTallyFile, error) {
	var none, doc judgeTallyFile
	st, err := os.Lstat(path)
	if err != nil {
		return none, err
	}
	if !st.Mode().IsRegular() || st.Size() > judgeTallySize {
		return none, fmt.Errorf("found %d bytes with mode %s, want a regular file of at most %d bytes", st.Size(), st.Mode(), judgeTallySize)
	}
	f, err := os.Open(path)
	if err != nil {
		return none, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, judgeTallySize))
	if err != nil {
		return none, err
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return none, errors.New("the file is not the JSON this judge writes")
	}
	if doc.Schema != 1 || doc.Network != network {
		return none, fmt.Errorf("found schema %d for network %q, want schema 1 for %q", doc.Schema, doc.Network, network)
	}
	since, period := doc.Counts.Since, doc.Counts.Period
	var ok bool
	if doc.Counts, ok = doc.Counts.Restore(now); !ok {
		return none, fmt.Errorf("found counts since %d under the period %q, want a time in the past and 32 hexadecimal digits", since, period)
	}
	maps.DeleteFunc(doc.Audits, func(id string, _ judgeTallyAudit) bool { return !judgeJobID.MatchString(id) })
	return doc, nil
}

// note changes what is known of one audit that is not counted yet; change says whether it changed anything.
func (t *judgeTally) note(id string, change func(*judgeTallyAudit) bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	a, known := t.audits[id]
	if !known {
		a.At = time.Now().Unix()
	}
	if a.Counted || !change(&a) {
		return
	}
	if !known {
		t.makeRoom()
	}
	t.audits[id] = a
	t.written()
}

// waits notes the stage of an abstention that a later attempt may still turn into a verdict. Once the seat holds a
// vote, what the judge reads after it changes nothing.
func (t *judgeTally) waits(id, stage string) {
	t.note(id, func(a *judgeTallyAudit) bool {
		// A seat just placed says nothing about a judgement: it never hides a stage already reached.
		if a.Held != "" || a.Abstained == stage && a.Verdict == "" || stage == "seat-placed" && a.Abstained+a.Verdict != "" {
			return false
		}
		a.Abstained, a.Verdict, a.Stage = stage, "", ""
		return true
	})
}

// late notes that a seat is sealed as an abstention near its deadline before any judgement of its job said why.
func (t *judgeTally) late(id string) {
	t.note(id, func(a *judgeTallyAudit) bool {
		if a.Held+a.Verdict != "" || a.Abstained != "" && a.Abstained != "seat-placed" {
			return false
		}
		a.Abstained = errJudgeOutOfTime.stage
		return true
	})
}

// missed notes that a commit phase ended on a seat without a vote. Nothing was sealed, whatever kept the judge.
func (t *judgeTally) missed(id string) {
	t.note(id, func(a *judgeTallyAudit) bool {
		if a.Held+a.Verdict != "" || a.Abstained == errJudgeCommitOver.stage {
			return false
		}
		a.Abstained = errJudgeCommitOver.stage
		return true
	})
}

// verdict notes the verdict of a judgement and its stage.
func (t *judgeTally) verdict(id string, v judgeTruth, stage string) {
	vote, ok := sealedVote(v)
	if !ok {
		return
	}
	t.note(id, func(a *judgeTallyAudit) bool {
		if a.Verdict != "" && a.Verdict == a.Held {
			return false
		}
		a.Verdict, a.Stage = voteName(vote), stage
		return true
	})
}

// holds notes the vote of this judge's seat, once it is written in its sealed record or on the chain.
func (t *judgeTally) holds(id string, vote int32) {
	name := voteName(vote)
	if vote == sealbox.VoteAbstainAnswer {
		name = voteName(sealbox.VoteAbstain)
	}
	t.note(id, func(a *judgeTallyAudit) bool {
		if a.Held == name || a.Held != "" && vote != sealbox.VoteValid && vote != sealbox.VoteInvalid {
			return false
		}
		a.Held = name
		return true
	})
}

// posted notes a verdict that a jury in the open holds.
func (t *judgeTally) posted(id string, v judgeTruth) {
	if vote, ok := sealedVote(v); ok {
		t.holds(id, vote)
	}
}

// dropped notes that the judge discarded a sealed record it never sent: the seat holds nothing again.
func (t *judgeTally) dropped(id string) {
	t.note(id, func(a *judgeTallyAudit) bool {
		changed := a.Held != ""
		a.Held = ""
		return changed
	})
}

// refused notes a vote that was turned down, once for a job and a stage however often the judge sends it again. A
// record can outlive its job (judge_sealed.go::sealedMove): what is turned down after the count is added to it.
func (t *judgeTally) refused(id, stage string) {
	if t == nil {
		return
	}
	add := func(a *judgeTallyAudit) bool {
		if slices.Contains(a.Refused, stage) {
			return false
		}
		a.Refused = append(slices.Clone(a.Refused), stage)
		return true
	}
	t.note(id, add)
	t.mu.Lock()
	defer t.mu.Unlock()
	if a := t.audits[id]; a.Counted && add(&a) {
		t.audits[id] = a
		telemetry.CountStage(&t.counts.Refused, stage)
		t.written()
	}
}

// judgeVoteRefused reads the fate of a vote's transaction for the counts. The chain refuses most votes at the
// simulation of `--gas auto`, before any broadcast: what comes back is the module's error and no transaction, which
// the judge handles as unconfirmed and tries again. A vote the chain already holds is not a refusal.
func judgeVoteRefused(status, detail string) bool {
	return status == "refused" || (status == "unconfirmed" && strings.Contains(detail, "failed to execute message") &&
		!strings.Contains(detail, "index already set"))
}

// close counts the audits of the jobs listed as resolved. A list may leave out a job whose dispute is open, on a node
// that is catching up (judge_sealed.go::sealedDuties), and JudgeSeats leaves out the resolved ones: a job missing from
// the list is counted only once the chain says it is resolved. close returns one such job to ask about, or "".
func (t *judgeTally) close(jobs []judgeJob, now time.Time) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	listed := make(map[string]bool, len(jobs))
	for _, job := range jobs {
		listed[job.id] = true
		if job.resolved {
			t.end(job.id)
		}
	}
	for id, a := range t.audits {
		if !a.Counted && !listed[id] && !now.Before(t.ask[id]) {
			t.ask[id] = now.Add(judgeTallyAskAgain)
			return id
		}
	}
	return ""
}

// resolved counts a job the chain says is resolved, or no longer knows.
func (t *judgeTally) resolved(id string, gone bool, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !gone || now.Sub(time.Unix(t.audits[id].At, 0)) >= judgeTallyGone {
		t.end(id)
	}
}

// end counts an audit from the vote its seat holds or, when it holds none, from the judge's last attempt. A vote whose
// judgement is not in the notes, from a kit older than them, counts nowhere: its stage is not known.
func (t *judgeTally) end(id string) {
	a, known := t.audits[id]
	if !known || a.Counted {
		return
	}
	outcome := a.Held
	if outcome == "" {
		outcome = a.Verdict
	}
	switch {
	case outcome == "" || outcome == voteName(sealbox.VoteAbstain):
		if a.Abstained != "" {
			telemetry.CountStage(&t.counts.Abstained, a.Abstained)
		}
	case outcome != a.Verdict:
	case outcome == voteName(sealbox.VoteValid):
		telemetry.CountStage(&t.counts.Valid, a.Stage)
	default:
		telemetry.CountStage(&t.counts.Invalid, a.Stage)
	}
	for _, stage := range a.Refused {
		telemetry.CountStage(&t.counts.Refused, stage)
	}
	t.audits[id] = judgeTallyAudit{At: a.At, Refused: a.Refused, Counted: true}
	delete(t.ask, id)
	t.written()
}

func (t *judgeTally) makeRoom() {
	for len(t.audits) >= judgeTallyJobs {
		oldest := ""
		for id, a := range t.audits {
			if b := t.audits[oldest]; oldest == "" || a.Counted && !b.Counted || a.Counted == b.Counted && a.At < b.At {
				oldest = id
			}
		}
		t.end(oldest)
		delete(t.audits, oldest)
	}
}

func (t *judgeTally) written() {
	select {
	case t.changed <- struct{}{}:
	default: // a write is already due and will take this change
	}
}

func (t *judgeTally) snapshot() telemetry.JudgeOutcomes {
	if t == nil {
		return telemetry.JudgeOutcomes{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.counts.Clone()
}

func (t *judgeTally) file() judgeTallyFile {
	t.mu.Lock()
	defer t.mu.Unlock()
	return judgeTallyFile{1, t.network, t.counts.Clone(), maps.Clone(t.audits)}
}

// closeCounts counts the audits that are over, at the end of a pass, with at most one question to the chain.
func (w *judgeWorker) closeCounts(jobs []judgeJob) {
	t := w.ledger.tally
	if t == nil {
		return
	}
	now := time.Now()
	id := t.close(jobs, now)
	if id == "" {
		return
	}
	d, gone, err := w.chain.judgeRead("get-job", id)
	if err != nil {
		return
	}
	job, err := judgeJobOf(obj(firstField(d, "job", "Job")), "get-job", true)
	if gone || (err == nil && job.id == id && job.resolved) {
		t.resolved(id, gone, now)
	}
}

// keep writes the counts after each change, on a goroutine of its own, until the function it returns is called. That
// function waits judgeTallyLastWrite at most, so a disk that hangs does not hold the judge.
func (t *judgeTally) keep() func() {
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		told := false
		write := func() {
			err := writeTelemetryJSON(t.path, t.file())
			if err != nil && !told {
				fmt.Fprintf(os.Stderr, "[judge] the stage counts could not be written to %s: %v. Judging goes on and the counts stay in memory, but a restart "+
					"loses what is not written. Check the free space and the owner of that folder.\n", t.path, err)
			}
			told = err != nil
		}
		for {
			select {
			case <-t.changed:
				write()
			case <-stop:
				select {
				case <-t.changed:
					write()
				default:
				}
				return
			}
		}
	}()
	return func() {
		close(stop)
		select {
		case <-done:
		case <-time.After(judgeTallyLastWrite):
		}
	}
}
