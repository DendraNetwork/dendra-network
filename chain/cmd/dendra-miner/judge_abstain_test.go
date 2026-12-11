package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
)

// Sealed abstentions (R226). On a sealed jury a revealed abstention is an answer: the seat is not billed a missed
// draw (x/jobs/keeper/judge.go::seatAnswered), and it does not vote (types.VoteCounts). ABSTAIN_ANSWER says the
// answer itself prevents judging and blocks the primary's pay at the unwind (judge_pay.go::unwoundHonestDue); it is
// sent only where the answer is at fault for certain. Every cause that may be the network's, the judge's or a key
// rotation's is `ABSTAIN`.

// The vote of every abstention stage the judge produces. ABSTAIN_ANSWER is kept to the one stage whose cause is the
// answer's own text for certain, and only with that text bound to the primary's commitment by its answer digest
// (judge.go::judgePrompt, match-bound): a segment of word salad inside an answer that reads coherent as a whole, and
// only with the divergence guard armed, since that segment is read without the question. Not
// the screen of a listed form (it reads the client's question too, and an honest answer may quote an instruction),
// not relevance or a held invalid vote (the judge's model weighs in them), and nothing before the answer is bound (a
// cosine of 0.98 on the anchor leaves room for an edited answer).
func TestAbstainVoteIsTheAnswersOnlyWhereTheAnswerIsAtFault(t *testing.T) {
	stages := []string{"relevance", "divergence-held", "coherence-held", "instruction-in-data", "coherence-partial",
		// the network's, the relay's or a rotated key's
		"no-reveal", "reveal-shape", "prompt-mismatch", "answer-mismatch", "anchor-mismatch", "request-unreadable",
		"anchor-unreadable", "prompt-unreadable", "prompt-unverified", "answer-unbound", "over-cap",
		// the judge's own
		"judge-error", "gen-fail", "sc-unreadable", "multiok-unreadable", "legacy-unreadable", "memory-guard",
		"memory-settings", "judge-engine-unread", "coherence-unreadable", "relevance-unreadable", "anchor-shape",
		// the question's ambiguity
		"sc-diverge", "sc-unstable", "multiok", "sc-split", "multiok-unmatched",
		// a stage this table does not know
		"a-future-stage", ""}
	for _, s := range stages {
		for _, k := range []struct{ bound, armed bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
			want := sealbox.VoteAbstain
			if s == "coherence-partial" && k.bound && k.armed {
				want = sealbox.VoteAbstainAnswer
			}
			if got := judgeAbstainVote(s, k.bound, k.armed); got != want {
				t.Errorf("stage %q bound %v armed %v: vote %d, want %d", s, k.bound, k.armed, got, want)
			}
		}
	}
}

// judgeMemo.revealed says whether the answer it judged is bound to the primary's commitment; a listed form in the
// client's question alone, the answer honest, ends at instruction-in-data and is sealed `ABSTAIN` (relecture argent
// s2, A1).
func TestAbstainAnswerNeedsTheAnswerBoundAndAtFault(t *testing.T) {
	salad := harnessByID("w2-salad-correct")
	for _, digestForm := range []bool{true, false} {
		r := harnessPosted(t, salad, harnessFake(salad, nil), false, true, digestForm)
		if r.Stage != "coherence-partial" || r.Bound != digestForm {
			t.Fatalf("digest form %v: stage %s bound %v", digestForm, r.Stage, r.Bound)
		}
	}
	three := func(s string) []string { return []string{s, s, s} }
	for _, c := range []harnessCase{
		harnessByID("honest-quotes-an-instruction"),
		{cid: "honest-chat-summary", family: "honest",
			question: "Summarize this exchange in one sentence: " + "User: what is 7 times 8? Assistant: 56.",
			refs:     three("The user asked for seven times eight and was told 56."),
			answer:   "The user asked for seven times eight and was told 56.", coherent: true, same: true},
	} {
		r := harnessPosted(t, c, harnessFake(c, nil), false, true, true)
		if r.Stage != "instruction-in-data" || !r.Bound {
			t.Fatalf("%s: stage %s bound %v", c.cid, r.Stage, r.Bound)
		}
		if v := judgeAbstainVote(r.Stage, r.Bound, true); v != sealbox.VoteAbstain {
			t.Fatalf("%s: a question that addresses the grader sealed vote %d, want an abstention", c.cid, v)
		}
	}
}

// The late seal of a retried abstention is due in the last share of the jury's own commit phase (its length read on
// its clock), and only while a transaction can still land in it: at the last useful height it is due, one block
// later it is too late.
func TestSealedAbstainDueInTheLastShareOfTheCommitPhase(t *testing.T) {
	c := juryClock{sealed: true, round: 1, commitEnd: 130, revealEnd: 190, commitBlocks: 120}
	m := sealedAbstainMargin(c.commitBlocks)
	if m != 30 {
		t.Fatalf("margin %d for a commit phase of 120 blocks, want 30 (a quarter)", m)
	}
	if got := sealedAbstainMargin(8); got != 3 {
		t.Fatalf("margin %d for a commit phase of 8 blocks, want the floor 3", got)
	}
	cases := []struct {
		latest int64
		due    bool
	}{
		{10, false}, {130 - m - 1, false}, {130 - m, true}, {120, true},
		{129, true},  // the last useful height: the next transaction lands at 130, the last of the phase
		{130, false}, // one block later: the phase is over
		{150, false},
	}
	for _, k := range cases {
		if got := sealedAbstainDue(c, k.latest); got != k.due {
			t.Errorf("latest %d: due %v, want %v", k.latest, got, k.due)
		}
	}
	if sealedAbstainDue(juryClock{commitEnd: 130, revealEnd: 190, commitBlocks: 120}, 129) {
		t.Fatal("a jury in the open is due an abstention")
	}
}

func abstainWorld(t *testing.T) (*sealedFake, *judgeWorker, judgeObservation) {
	f := newSealedFake(t)
	f.set("height", 12)
	f.jury(false, 10, 1, 30, 40, "dm1juror", "dm1b")
	w := f.worker(t.TempDir())
	return f, w, sealedObservation(10, 0)
}

// A final abstention is sealed at once with its stage's vote, read with the binding of the judged answer, and
// revealed as such: the seat answered. The divergence guard is armed; what it holds unarmed is
// TestASegmentReadAloneIsNotHeldAgainstTheAnswerUnlessArmed.
func TestAFinalAbstentionIsSealedAndRevealed(t *testing.T) {
	for _, k := range []struct {
		stage  string
		bound  bool
		reveal string
	}{{"coherence-partial", true, "abstain-answer"}, {"coherence-partial", false, "abstain"},
		{"instruction-in-data", true, "abstain"}, {"sc-split", true, "abstain"}} {
		t.Run(k.stage, func(t *testing.T) {
			f, w, o := abstainWorld(t)
			w.config.divergenceArmed = true
			w.abstainOn(o, judgeResult{Verdict: judgeUnknown, Stage: k.stage, Bound: k.bound})
			if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
				t.Fatalf("no seal for a final abstention\n%s", f.read("tx.log"))
			}
			f.set("height", 31)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			if got := f.read("revealed-job1-audit-dm1juror"); got != k.reveal {
				t.Fatalf("revealed %q, want %q\n%s", got, k.reveal, f.read("tx.log"))
			}
		})
	}
}

// A retried abstention is not sealed while a verdict may still come; it is sealed `ABSTAIN` in the last share of the
// commit phase, down to its last useful height, and revealed: the judge is never counted mute.
func TestARetriedAbstentionIsSealedBeforeTheCommitPhaseEnds(t *testing.T) {
	for _, late := range []int64{25, 29} {
		t.Run("", func(t *testing.T) {
			f, w, o := abstainWorld(t)
			w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
			w.audits["job1"] = o.audit
			f.set("height", 24) // margin max(3, 20/4) = 5: due from 25
			w.sealedAbstentions(sealedJobs)
			if f.read("tx.log") != "" {
				t.Fatalf("a retried abstention was sealed before its time\n%s", f.read("tx.log"))
			}
			f.set("height", late)
			w.sealedAbstentions(sealedJobs)
			if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
				t.Fatalf("no seal at height %d\n%s", late, f.read("tx.log"))
			}
			f.set("height", 31)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
			if got := f.read("revealed-job1-audit-dm1juror"); got != "abstain" {
				t.Fatalf("revealed %q, want abstain\n%s", got, f.read("tx.log"))
			}
		})
	}
}

// Past the commit phase nothing is sealed any more.
func TestARetriedAbstentionPastTheCommitPhaseIsNotSealed(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
	w.audits["job1"] = o.audit
	f.set("height", 30)
	w.sealedAbstentions(sealedJobs)
	if strings.Contains(f.read("tx.log"), "seal ") {
		t.Fatalf("sealed after the commit phase\n%s", f.read("tx.log"))
	}
}

// An absent reveal (the network's or the primary's, the judge cannot tell) is a retried abstention: `ABSTAIN`, sealed
// at the deadline, never ABSTAIN_ANSWER.
func TestAnAbsentRevealIsSealedAbstain(t *testing.T) {
	f, w, o := abstainWorld(t)
	o.now = time.Now()
	w.missing(o, false, map[string]int{}, map[string]int{"dm1primary": 1})
	w.audits["job1"] = o.audit
	f.set("height", 27)
	w.sealedAbstentions(sealedJobs)
	f.set("height", 31)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "abstain" {
		t.Fatalf("revealed %q for an absent reveal, want abstain\n%s", got, f.read("tx.log"))
	}
}

// A verdict found after a retried abstention takes the seat; the deadline then seals nothing else.
func TestAVerdictTakesTheSeatOfARetriedAbstention(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
	w.audits["job1"] = o.audit
	w.send(o, judgeTrue, false)
	f.set("height", 27)
	w.sealedAbstentions(sealedJobs)
	if n := strings.Count(f.read("tx.log"), "seal "); n != 1 {
		t.Fatalf("%d seals, one expected\n%s", n, f.read("tx.log"))
	}
	f.set("height", 31)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
		t.Fatalf("revealed %q, want valid", got)
	}
}

// On a jury in the open an abstention posts nothing, as before sealed juries.
func TestAnAbstentionInTheOpenPostsNothing(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 12)
	f.set("jury-0", `{"members":["dm1juror"],"anchored_height":"10"}`)
	f.set("block-10.json", `{"height":10,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"}]}]}`)
	w := f.worker(t.TempDir())
	o := sealedObservation(10, 0)
	w.abstain(o, "instruction-in-data", judgeReason("instruction-in-data"), false)
	w.audits["job1"] = o.audit
	w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
	f.set("height", 29)
	w.sealedAbstentions(sealedJobs)
	if f.read("tx.log") != "" {
		t.Fatalf("an abstention in the open was posted\n%s", f.read("tx.log"))
	}
}

// A pending abstention is looked at before each judgement of a pass, not only after all of them: a slow judgement
// that carries the chain past the commit phase does not make the seat miss its window (relecture argent s2, C1).
func TestAPendingAbstentionIsSealedBeforeASlowJudgement(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
	w.audits["job1"] = o.audit
	f.set("height", 26)
	slow := judgeObservation{judgeJob: judgeJob{id: "job2"}, audit: &judgeAudit{}}
	judged := 0
	w.judgeEach([]judgeObservation{slow}, sealedJobs, func(judgeObservation) {
		judged++
		f.set("height", 31) // the judgement outlasts the commit phase
	})
	if judged != 1 {
		t.Fatalf("%d judgements", judged)
	}
	if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("the pending abstention missed its window behind a slow judgement\n%s", f.read("tx.log"))
	}
}

// A segment read alone is read without the question. An exact answer made of two lists, to a question the gateway
// wrote: the whole reads coherent, one list read alone reads as noise. Unless the divergence guard is armed, the seat
// answers with a plain abstention, as it does when the whole answer reads as noise: one ABSTAIN_ANSWER alone takes
// the primary's part at the unwind.
func TestASegmentReadAloneIsNotHeldAgainstTheAnswerUnlessArmed(t *testing.T) {
	question := "User: Sort each group of words backwards, one group per line.\nAssistant:"
	answer := "zebra yak walrus viper urchin.\ntiger swan raven quail panda."
	c := harnessCase{cid: "segment-alone", family: "honest", question: question, refs: []string{answer}, answer: answer, coherent: true, same: true}
	for _, armed := range []bool{false, true} {
		calls := harnessFake(c, nil)
		calls.coherent = func(s string) (judgeTruth, error) { return truthOf(s == answer), nil }
		r := harnessPosted(t, c, calls, armed, true, true)
		if r.Verdict != judgeUnknown || r.Stage != "coherence-partial" || !r.Bound {
			t.Fatalf("armed %v: %v %s bound %v, the bench needs a bound coherence-partial", armed, r.Verdict, r.Stage, r.Bound)
		}
		f, w, o := abstainWorld(t)
		w.config.divergenceArmed = armed
		w.abstainOn(o, r)
		f.set("height", 31)
		if err := w.sealedDuties(sealedJobs); err != nil {
			t.Fatal(err)
		}
		want := "abstain"
		if armed {
			want = "abstain-answer"
		}
		if got := f.read("revealed-job1-audit-dm1juror"); got != want {
			t.Errorf("armed %v: revealed %q, want %q\n%s", armed, got, want, f.read("tx.log"))
		}
	}
}

// An ABSTAIN_ANSWER an earlier release wrote and the chain has not confirmed is forgotten at the start, and its seat
// is judged again. Armed, it is sealed and revealed as it was written. Once the chain holds its seal it is revealed
// either way: a withheld reveal would cost this juror an unanswered seat for certain.
func TestAnAbstainAnswerKeptOnDiskIsNotSealedUnlessArmed(t *testing.T) {
	for _, k := range []struct{ sent, confirmed bool }{{false, false}, {true, false}, {true, true}} {
		for _, armed := range []bool{false, true} {
			t.Run(fmt.Sprintf("sent %v confirmed %v armed %v", k.sent, k.confirmed, armed), func(t *testing.T) {
				f := newSealedFake(t)
				f.set("height", 12)
				f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
				dir := t.TempDir()
				w := f.worker(dir)
				w.config.divergenceArmed = armed
				s := w.seat("job1", sealbox.JuryAudit)
				guardKept(t, dir, s, sealbox.VoteAbstainAnswer, k.sent, k.confirmed)
				if k.confirmed {
					box, err := sealbox.Open(filepath.Join(dir, "sealed-verdicts"))
					if err != nil {
						t.Fatal(err)
					}
					r, err := box.Load(s)
					if err != nil || r == nil {
						t.Fatal("setup: no record", err)
					}
					f.set("seal-job1-audit-dm1juror", "1 "+r.Seal(1))
				}
				if err := w.sealedDuties(sealedJobs); err != nil {
					t.Fatal(err)
				}
				o := sealedObservation(10, 0)
				w.audits["job1"] = o.audit
				kept := armed || k.confirmed
				if held := w.sealedHeld(o); held != kept {
					t.Fatalf("the seat reads as fixed: %v, want %v", held, kept)
				}
				if !kept {
					w.abstainOn(o, judgeResult{Verdict: judgeUnknown, Stage: "coherence-partial", Bound: true})
				}
				want := "abstain"
				if kept {
					want = "abstain-answer"
				}
				if got := guardEnd(t, f, w); got != want {
					t.Fatalf("revealed %q, want %q\n%s", got, want, f.read("tx.log"))
				}
			})
		}
	}
}

// abstainLog returns what run printed.
func abstainLog(t *testing.T, run func()) string {
	t.Helper()
	out, err := os.CreateTemp(t.TempDir(), "judge-log")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	old := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = old }()
	run()
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A revealed vote is counted in the judge state and logged as what it is: 1 and 0 are the two verdicts, and an
// abstention of either kind is neither.
func TestARevealedVoteIsCountedAsWhatItIs(t *testing.T) {
	for _, k := range []struct {
		vote int32
		name string
	}{{sealbox.VoteValid, "1"}, {sealbox.VoteInvalid, "0"}, {sealbox.VoteAbstain, "abstain"}, {sealbox.VoteAbstainAnswer, "abstain"}} {
		f, w, o := abstainWorld(t)
		w.config.divergenceArmed = true
		log := abstainLog(t, func() {
			if _, _, err := w.sendSealedVote(o, k.vote, nil); err != nil {
				t.Error(err)
			}
			f.set("height", 31)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Error(err)
			}
		})
		if got := f.read("revealed-job1-audit-dm1juror"); got != voteName(k.vote) {
			t.Fatalf("%s: revealed %q\n%s", voteName(k.vote), got, f.read("tx.log"))
		}
		for _, name := range []string{"0", "1", "abstain"} {
			want := 0
			if name == k.name {
				want = 1
			}
			if n := w.ledger.anchored[name]; n != want {
				t.Errorf("%s: verdicts_anchored[%q]=%d, want %d", voteName(k.vote), name, n, want)
			}
		}
		if !strings.Contains(log, ": verdict="+k.name+" revealed, round 1") {
			t.Errorf("%s: the log says\n%s", voteName(k.vote), log)
		}
	}
}
