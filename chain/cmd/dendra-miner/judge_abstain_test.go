package main

import (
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
// (judge.go::judgePrompt, match-bound): a segment of word salad inside an answer that reads coherent as a whole, the
// reading the chain already trusts for an invalid vote (coherence). Not the screen of a listed form (it reads the
// client's question too, and an honest answer may quote an instruction), not relevance or a held divergence (the
// judge's model and the client's question weigh in them), and nothing before the answer is bound (a cosine of 0.98
// on the anchor leaves room for an edited answer).
func TestAbstainVoteIsTheAnswersOnlyWhereTheAnswerIsAtFault(t *testing.T) {
	stages := []string{"relevance", "divergence-held", "instruction-in-data", "coherence-partial",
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
		for _, bound := range []bool{false, true} {
			want := sealbox.VoteAbstain
			if s == "coherence-partial" && bound {
				want = sealbox.VoteAbstainAnswer
			}
			if got := judgeAbstainVote(s, bound); got != want {
				t.Errorf("stage %q bound %v: vote %d, want %d", s, bound, got, want)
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
		if v := judgeAbstainVote(r.Stage, r.Bound); v != sealbox.VoteAbstain {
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
// revealed as such: the seat answered.
func TestAFinalAbstentionIsSealedAndRevealed(t *testing.T) {
	for _, k := range []struct {
		stage  string
		bound  bool
		reveal string
	}{{"coherence-partial", true, "abstain-answer"}, {"coherence-partial", false, "abstain"},
		{"instruction-in-data", true, "abstain"}, {"sc-split", true, "abstain"}} {
		t.Run(k.stage, func(t *testing.T) {
			f, w, o := abstainWorld(t)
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
