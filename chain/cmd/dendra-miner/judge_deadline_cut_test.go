package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
)

// The seats that a cut judgement, a dropped vote, a slow node or a hung engine could leave without an answer.

const twoJobs = `{"job":[{"job_id":"job2","miner_id":"dm1primary","state":"open+paid+optimistic+disputed"},{"job_id":"job1","miner_id":"dm1primary","state":"open+paid+optimistic+disputed"}],"pagination":{}}`

// patchCLI installs the fake chain with one passage of its script replaced.
func (f *sealedFake) patchCLI(old, new string) {
	f.t.Helper()
	if strings.Count(sealedChain, old) != 1 {
		f.t.Fatalf("setup: %q is not once in the fake chain", old)
	}
	fakeCLI(f.t, strings.NewReplacer(`"$FAKE_STATE"`, `'`+f.state+`'`, "$FAKE_CID", "dendra-bench").Replace(strings.Replace(sealedChain, old, new, 1)))
}

// drawJob2 opens a jury on job2 at height 21 with this judge on it, its commit phase ending at 40.
func (f *sealedFake) drawJob2() {
	f.put("block-21.json", `{"height":21,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job2"},{"key":"round","value":"1"},{"key":"commit_end","value":"40"},{"key":"reveal_end","value":"50"}]}]}`)
	f.put("jury-job2-0", `{"members":["dm1juror"],"anchored_height":"21"}`)
	f.put("commit_end", "40")
	f.put("reveal_end", "50")
	f.put("height", "22")
	f.put("list-job", twoJobs)
}

const sealOfJob2 = "seal-job2-audit-dm1juror"

// A vote that this judge no longer sends (an ABSTAIN_ANSWER from an older kit, an invalid vote with the guard not
// armed) is dropped once the chain is known not to hold it. Its seat is then answered like any other, even if the judge
// cannot judge.
func TestASeatWhoseKeptVoteIsDroppedIsAnswered(t *testing.T) {
	for _, vote := range []int32{sealbox.VoteAbstainAnswer, sealbox.VoteInvalid} {
		for _, sent := range []bool{false, true} {
			t.Run(fmt.Sprintf("vote %d sent %v", vote, sent), func(t *testing.T) {
				f, _, w := deadlineWorld(t, true)
				w.config.divergenceArmed = false
				guardKept(t, w.dir, w.seat("job1", sealbox.JuryAudit), vote, sent, false)
				w.serving.judge.gate = refusingGate{false}
				reviewPasses(t, f, w, 11, 12, 16, 17, 18, 21, 22)
				if got := f.read(revealOfJob1); got != "abstain" {
					t.Fatalf("sealed %q, revealed %q, want abstain\n%s", f.read(sealOfJob1), got, f.read("tx.log"))
				}
				resolve(w, "job1")
				wantStages(t, w, nil, nil, stages{"judge-not-served": 1}, nil)
			})
		}
	}
}

// A judgement that starts is what the seat waits for from then on: cut, it counts as out of time, not under the refusal
// that came before.
func TestACutJudgementAfterARefusalCountsAsOutOfTime(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	w.serving.judge.gate = refusingGate{false}
	reviewPasses(t, f, w, 11)
	w.serving.judge.gate = refusingGate{true}
	go func() { <-e.entered; f.put("height", "17") }()
	inTime(t, e, "the judgement", func() { _ = w.pass() })
	reviewPasses(t, f, w, 18, 21)
	resolve(w, "job1")
	wantStages(t, w, nil, nil, stages{"out-of-time": 1}, nil)
}

// The clock can run ahead of a chain that stood still. A judgement it cut is made again while its seat can still vote.
func TestAJudgementCutByTheClockIsMadeAgain(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	w.sealed.block = 50 * time.Millisecond
	inTime(t, e, "the judgement", func() { _ = w.pass() })
	if _, _, hungUp := e.numbers(); hungUp != 1 || f.read(sealOfJob1) != "" {
		t.Fatalf("setup: %d calls cut, seal %q", hungUp, f.read(sealOfJob1))
	}
	e.release()
	w.sealed.block = 0
	reviewPasses(t, f, w, 12, 21)
	if got := f.read(revealOfJob1); got != "valid" {
		t.Fatalf("revealed %q, want valid: the engine answers since height 12 and the phase ends at 20\n%s", got, f.read("tx.log"))
	}
	resolve(w, "job1")
	wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)
}

// A redo seat placed during the judgement of its job has a later deadline than the audit seat: the judgement goes on
// past the audit seat's time, and its verdict takes the redo seat.
func TestARedoSeatPlacedDuringAJudgementGivesItMoreTime(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	w.sealed.block = 300 * time.Millisecond // the audit seat alone leaves 2.7 s
	go func() {
		<-e.entered
		started := time.Now()
		f.put("block-12.json", `{"height":12,"finalize_block_events":[{"type":"redo_committee_anchored","attributes":[{"key":"job_id","value":"job1"},{"key":"commit_end","value":"60"},{"key":"reveal_end","value":"70"}]}]}`)
		f.put("jury-1", `{"members":["dm1juror"],"anchored_height":"12"}`)
		f.put("height", "13")
		time.Sleep(time.Second)
		f.put("height", "17")
		f.waitFor(sealOfJob1)
		f.put("commit_end", "60")
		f.put("reveal_end", "70")
		f.put("height", "22")
		time.Sleep(4*time.Second - time.Since(started))
		e.release()
	}()
	inTime(t, e, "the judgement", func() { _ = w.pass() })
	if _, _, hungUp := e.numbers(); hungUp != 0 {
		t.Errorf("the judgement was cut at the deadline of the audit seat")
	}
	reviewPasses(t, f, w, 61, 62)
	if got := f.read("revealed-job1-redo-dm1juror"); got != "valid" {
		t.Fatalf("the redo seat revealed %q, want valid\n%s", got, f.read("tx.log"))
	}
}

// The node can take longer to give the job list than a seat has left. The seats already known are answered meanwhile.
func TestASlowJobListDoesNotHoldTheDeadlines(t *testing.T) {
	f, e, w := deadlineWorld(t, false)
	f.patchCLI("  \"query jobs list-job\"*)\n", `  "query jobs list-job"*)
    if [ -e "$S/list-slow" ]; then : > "$S/list-entered"; while [ -e "$S/list-slow" ]; do sleep 0.05; done; fi
`)
	w.options.pause = 300 * time.Millisecond
	f.drawJob2()
	sealed := ""
	go func() {
		defer e.release()
		<-e.entered
		f.put("list-slow", "1")
		for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(f.state, "list-entered")); err == nil {
				break
			}
		}
		f.put("height", "36")
		sealed = f.waitFor(sealOfJob2)
		f.put("height", "41")
		_ = os.Remove(filepath.Join(f.state, "list-slow"))
	}()
	inTime(t, e, "the pass", func() { _ = w.pass() })
	if _, err := os.Stat(filepath.Join(f.state, "list-entered")); err != nil {
		t.Fatal("setup: the list was not read during the judgement")
	}
	if !strings.HasPrefix(sealed, "1 ") {
		t.Fatalf("job2 was not sealed while the list was read\n%s", f.read("tx.log"))
	}
}

// A call that fails because the judgement's time is over says so wherever it was: the reading of the loaded models
// before a call, or the call itself. It never counts against the references.
func TestACutAnywhereInACallIsOutOfTime(t *testing.T) {
	_, e, w := deadlineWorld(t, true)
	e.release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.engine.ctx = ctx
	calls, limit := w.engine.calls(&w.chain), 90
	_, compare := calls.compare("q", "a", "b")
	_, generate := calls.generate("q", &limit, 0)
	w.engine.shared = true // the shared engine reads its loaded models before a generation too
	_, shared := calls.generate("q", &limit, 0)
	for name, err := range map[string]error{"compare": compare, "generate": generate, "generate, shared engine": shared} {
		s := &judgeSplit{refs: []string{"a", "b"}}
		_, _ = s.failed(err, judgeConfig{genRetries: 2}, true)
		if judgeErrorStage(err) != "out-of-time" || s.failures != 0 {
			t.Errorf("%s: stage %q, %d failures, want out-of-time and none", name, judgeErrorStage(err), s.failures)
		}
	}
	if err := w.engine.cut(nil); err != nil {
		t.Errorf("a call that had answered before the cut fails: %v", err)
	}
}

// An engine that takes the connection and never answers holds the judge's first call. The seats are answered meanwhile.
func TestSeatsAreAnsweredWhileTheEngineHangsAtTheStart(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	stop := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	}))
	defer hung.Close()
	w.unproven, w.engine.shared, w.engine.reference.Endpoint = true, false, hung.URL
	go func() {
		defer close(stop)
		time.Sleep(200 * time.Millisecond)
		f.put("height", "17")
		f.waitFor(sealOfJob1)
		f.put("height", "21")
		f.waitFor(revealOfJob1)
		f.put("height", "40")
	}()
	inTime(t, e, "the pass", func() { _ = w.pass() })
	if got := f.read(revealOfJob1); got != "abstain" {
		t.Fatalf("revealed %q, want abstain\n%s", got, f.read("tx.log"))
	}
}

// A seat missed while the judge could not judge is not one it answered: nothing was sealed, and the count says so.
func TestAMissedSeatIsNotCountedAsAnAbstention(t *testing.T) {
	f, _, w := deadlineWorld(t, true)
	w.serving.judge.gate = refusingGate{false}
	reviewPasses(t, f, w, 11, 20, 21)
	if f.read("tx.log") != "" {
		t.Fatalf("setup: something was sent\n%s", f.read("tx.log"))
	}
	resolve(w, "job1")
	wantStages(t, w, nil, nil, stages{"commit-over": 1}, nil)
}

// A job whose jury does not hold this judge waits for nothing: no abstention is counted for it while the judge cannot
// judge.
func TestAJobWithoutASeatHoldsNoAbstention(t *testing.T) {
	f, _, w := deadlineWorld(t, true)
	f.jury(false, 10, 1, 20, 30, "dm1a", "dm1b")
	w.serving.judge.gate = refusingGate{false}
	reviewPasses(t, f, w, 11, 17, 19)
	if a := w.audits["job1"]; a == nil || a.abstainPending || f.read("tx.log") != "" {
		t.Fatalf("audit %+v\n%s", a, f.read("tx.log"))
	}
	resolve(w, "job1")
	wantStages(t, w, nil, nil, nil, nil)
}

// The known deadlines come before the reading of other seats: here each new seat takes a node four blocks to answer.
func TestADeadlineComesBeforeTheReadingOfOtherSeats(t *testing.T) {
	f, _, w := deadlineWorld(t, true)
	f.patchCLI("    case \"$1\" in pruned-*)", `    if [ -e "$S/slow-$1" ]; then sleep 0.4; cat "$S/slow-$1" > "$S/height"; rm "$S/slow-$1"; fi
    case "$1" in pruned-*)`)
	w.serving.judge.gate = refusingGate{false}
	w.options.pause = time.Hour
	reviewPasses(t, f, w, 11)
	row := func(id string) string {
		return fmt.Sprintf(`{"job_id":%q,"miner_id":"dm1primary","state":"open+paid+optimistic+disputed"}`, id)
	}
	f.set("list-job", `{"job":[`+row("job1")+","+row("job2")+","+row("job3")+`],"pagination":{}}`)
	for job, height := range map[string]int{"job2": 17, "job3": 21} {
		f.set("jury-"+job+"-0", `{"members":["dm1a"],"anchored_height":"0"}`)
		f.set("slow-"+job, height)
	}
	w.sealed.every = 300 * time.Millisecond
	f.set("height", 13)
	if err := w.pass(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(f.read(sealOfJob1), "1 ") {
		t.Fatalf("the phase of job1 passed behind the seats of the other jobs\n%s", f.read("tx.log"))
	}
}

// A verdict reached and not sent yet is still the judge's when its gate refuses, and it counts where it was reached.
func TestARefusalDoesNotHideAReachedVerdict(t *testing.T) {
	f, _, w := deadlineWorld(t, true)
	w.serving.judge.gate = refusingGate{false}
	w.ledger.tally.verdict("job1", judgeTrue, "sc-valid")
	w.audits["job1"] = &judgeAudit{vote: judgeTrue}
	reviewPasses(t, f, w, 11, 21)
	if got := f.read(revealOfJob1); got != "valid" {
		t.Fatalf("revealed %q, want valid\n%s", got, f.read("tx.log"))
	}
	resolve(w, "job1")
	wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)
}

// The bound of a judgement is the last deadline among the seats that still wait for a vote. A seat without a deadline
// sets none.
func TestTheBoundOfAJudgementFollowsItsOpenSeats(t *testing.T) {
	const at = 12
	for _, tc := range []struct {
		name            string
		auditAt, redoAt int64
		redoEnd         int64 // 0: a jury in the open
		held            []int32
		left            int64
		known           bool
	}{
		{"the audit seat alone", 10, 0, 60, nil, 20 - at, true},
		{"the later of two seats", 10, 9, 60, nil, 60 - at, true},
		{"the later of two seats, read first", 10, 9, 15, nil, 20 - at, true},
		{"the later seat holds its vote", 10, 9, 60, []int32{sealbox.JuryRedo}, 20 - at, true},
		{"every seat holds its vote", 10, 9, 60, []int32{sealbox.JuryAudit, sealbox.JuryRedo}, 0, false},
		{"a jury in the open", 10, 9, 0, nil, 0, false},
		{"a seat not read yet", 0, 9, 60, nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, w := deadlineWorld(t, true)
			f.set("height", at)
			clock := ""
			if tc.redoEnd != 0 {
				clock = fmt.Sprintf(`,{"key":"commit_end","value":"%d"},{"key":"reveal_end","value":"%d"}`, tc.redoEnd, tc.redoEnd+10)
			}
			f.set("block-9.json", `{"height":9,"finalize_block_events":[{"type":"redo_committee_anchored","attributes":[{"key":"job_id","value":"job1"}`+clock+`]}]}`)
			f.set("block-0.json", f.read("block-10.json")) // a node that answers for height 0 with another block
			box, err := w.sealedBox()
			if err != nil {
				t.Fatal(err)
			}
			for _, jury := range tc.held {
				if _, err := box.Create(w.seat("job1", jury), sealbox.VoteAbstain); err != nil {
					t.Fatal(err)
				}
			}
			o := sealedObservation(tc.auditAt, tc.redoAt)
			o.audit.onAudit = true
			if left, known := w.commitBlocksLeft(o); left != tc.left || known != tc.known {
				t.Fatalf("%d blocks left, known %v; want %d, %v", left, known, tc.left, tc.known)
			}
		})
	}
}

// A clock read for one anchoring height is not the clock of a jury anchored at another.
func TestAClockBelongsToItsAnchor(t *testing.T) {
	f, _, w := deadlineWorld(t, true)
	if _, err := w.sealedBox(); err != nil {
		t.Fatal(err)
	}
	f.set("block-12.json", `{"height":12,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"},{"key":"commit_end","value":"40"},{"key":"reveal_end","value":"50"}]}]}`)
	f.set("height", 45)
	s := w.seat("job1", sealbox.JuryAudit)
	for at, want := range map[int64]int64{10: 20, 12: 40} {
		// At 45 both clocks are final, the state in which a kept clock is given back without a read.
		if c, err := w.juryClockAt(s, at, 45); err != nil || !c.final || c.commitEnd != want {
			t.Fatalf("anchored at %d: %+v %v, want a commit phase ending at %d", at, c, err, want)
		}
	}
}

// An abstention cut in the last share of the phase is sealed before the judge calls the job done.
func TestACutInTheLastShareSealsAtOnce(t *testing.T) {
	f, _, w := deadlineWorld(t, true)
	f.set("height", 17)
	a := &judgeAudit{onAudit: true, auditAt: 10}
	w.audits["job1"] = a
	w.outOfTime(judgeObservation{judgeJob: judgeJob{id: "job1", primary: "dm1primary", disputed: true}, audit: a})
	if !strings.HasPrefix(f.read(sealOfJob1), "1 ") || !a.done || w.ledger.abstentions["out-of-time"] != 1 {
		t.Fatalf("seal %q, done %v, abstentions %v", f.read(sealOfJob1), a.done, w.ledger.abstentions)
	}
}
