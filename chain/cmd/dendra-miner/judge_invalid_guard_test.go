package main

import (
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

// The guard of the invalid vote (DENDRA_JUDGE_DIVERGENCE_SLASH): while it is not armed, no path of the judge seals,
// reveals or posts an invalid vote, whatever the stage that reached one, and whatever an earlier release of the kit
// left on disk or on the chain. Armed, each path votes as it did. On the first sealed juries of the mainnet the
// coherence stage, which reads the answer without its question, voted invalid on exact answers: these are the four of
// the first sanctions.
var guardExactAnswers = []struct{ question, answer string }{
	{"User: Reverse this list: 5, 1, 2, 9. List only.\nAssistant:", "9, 2, 1, 5"},
	{"User: Return only these letters, same case: XUwgjPEHza\nAssistant:", "XUwgjPEHza"},
	{"User: Return all printed lines, with no code fence.\ntotal = 0\nfor n in [30, 68, 70]:\n    total += n\n    print(total)\nAssistant:", "30\n98\n168"},
	{"User: Return only these letters, same case: sHPimmTCKX\nAssistant:", "sHPimmTCKX"},
}

// The coherence stage alone holds its invalid vote: a named, final abstention on each of the three ways it is
// reached, the full judgement, a request whose cap does not read, and a commit with no question commitment.
func TestCoherenceAloneNeverVotesInvalidUnlessArmed(t *testing.T) {
	limit := 96
	for _, c := range guardExactAnswers {
		for _, way := range []struct {
			name string
			cap  *int
			pc   string
		}{
			{"full judgement", &limit, digest([]byte(harnessSalt + "|" + c.question))},
			{"bound answer", &limit, digest([]byte(harnessSalt+"|"+c.question)) + ":" + answerCommitment(harnessSalt, c.answer)},
			{"cap unreadable", nil, digest([]byte(harnessSalt + "|" + c.question))},
			{"cap unreadable, bound answer", nil, digest([]byte(harnessSalt+"|"+c.question)) + ":" + answerCommitment(harnessSalt, c.answer)},
			{"no question commitment", &limit, ""},
		} {
			for _, armed := range []bool{false, true} {
				f := harnessFake(harnessCase{question: c.question, answer: c.answer, refs: []string{c.answer}, same: true}, nil)
				f.fields = func(string) (object, error) {
					return object{"prompt": way.pc, "result": featureEmbed(c.answer)}, nil
				}
				f.root = func(string) (string, error) { return featureEmbed(c.answer), nil }
				f.embed = func(s string) (string, error) { return featureEmbed(s), nil }
				cfg := defaultJudgeConfig()
				cfg.genDelay, cfg.divergenceArmed = 0, armed
				var memo judgeMemo
				for pass := 1; pass <= 2; pass++ { // the second reads the memo of the first
					r, err := memo.revealed("job", "m-prim", "judge", object{"prompt": c.question, "answer": c.answer, "psalt": harnessSalt}, way.cap, cfg, f)
					if err != nil {
						t.Fatal(err)
					}
					want, stage := judgeUnknown, "coherence-held"
					if armed {
						want, stage = judgeFalse, "coherence"
					}
					if r.Verdict != want || r.Stage != stage {
						t.Errorf("%q, %s, armed %v, pass %d: %v %s, want %v %s", c.answer, way.name, armed, pass, r.Verdict, r.Stage, want, stage)
					}
					if v := judgeAbstainVote(r.Stage, r.Bound, armed); !armed && v != sealbox.VoteAbstain {
						t.Errorf("%q, %s: sealed as vote %d, want a plain abstention", c.answer, way.name, v)
					}
				}
			}
		}
	}
	if judgeRetry("coherence-held") || judgeReason("coherence-held") == judgeReason("") {
		t.Error("coherence-held is retried or has no reason of its own")
	}
}

// No stage of judgeDivergence leaves an invalid vote unless armed, a stage it does not know included.
func TestNoStageVotesInvalidUnlessArmed(t *testing.T) {
	for _, stage := range []string{"coherence", "slash", "legacy", "a-future-stage", ""} {
		if v, s := judgeDivergence(judgeFalse, stage, false); v != judgeUnknown || s == stage {
			t.Errorf("stage %q: %v %s", stage, v, s)
		}
	}
	for _, stage := range []string{"coherence", "slash", "legacy"} {
		if v, s := judgeDivergence(judgeFalse, stage, true); v != judgeFalse || s != stage {
			t.Errorf("armed, stage %q: %v %s", stage, v, s)
		}
	}
	if v, s := judgeDivergence(judgeTrue, "sc-valid", false); v != judgeTrue || s != "sc-valid" {
		t.Errorf("a valid vote was held: %v %s", v, s)
	}
}

// guardEngine is an engine whose judge model answers no to every question, and the relay of job1's request.
func guardEngine(t *testing.T, request bool) *slowEngine {
	e := &slowEngine{entered: make(chan struct{}), gate: make(chan struct{})}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/ps":
			_, _ = w.Write([]byte(`{"models":[{"name":"judge-model:latest","context_length":4096}]}`))
		case r.URL.Path == "/api/embed":
			chatModelCannotEmbed(w)
		case r.URL.Path == "/api/chat":
			_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"NO"},"prompt_eval_count":608,"done":true}`))
		case r.URL.Path == "/req/job1__dm1primary" && request:
			_, _ = w.Write([]byte(`{"max_out": 90}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// guardEnd plays the rest of a jury (commit phase 10 to 20, reveal phase to 30) and returns what the chain holds.
func guardEnd(t *testing.T, f *sealedFake, w *judgeWorker) string {
	t.Helper()
	for _, h := range []int{18, 19, 21, 25, 29} {
		f.set("height", h)
		w.sealedAbstentions(sealedJobs)
		if err := w.sealedDuties(sealedJobs); err != nil {
			t.Fatal(err)
		}
	}
	return f.read("revealed-job1-audit-dm1juror")
}

// guardVote is the vote a bench expects: what the armed judge reveals, or an abstention.
func guardVote(armed bool) string {
	if armed {
		return "invalid"
	}
	return "abstain"
}

// The whole worker, from the judge model's "no" to the chain: the seat answers with an abstention, no seal opens on
// an invalid vote; armed, it votes invalid.
func TestTheWorkerAbstainsWhereTheCoherenceStageSaysNo(t *testing.T) {
	for _, request := range []bool{true, false} {
		for _, armed := range []bool{false, true} {
			t.Run(fmt.Sprintf("request read %v armed %v", request, armed), func(t *testing.T) {
				f, _ := redoWorld(t)
				if err := os.Remove(filepath.Join(f.state, "jury-1")); err != nil {
					t.Fatal(err)
				}
				t.Setenv("DENDRA_STATUS_FILE", filepath.Join(t.TempDir(), "status.json"))
				f.set("height", 12)
				f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
				w := f.slowWorker(guardEngine(t, request), t.TempDir())
				w.config = defaultJudgeConfig()
				w.config.divergenceArmed = armed
				o := redoObservation(redoPrompt)
				o.audit.onAudit, o.audit.auditAt, o.audit.onRedo, o.audit.redoAt = true, 10, false, 0
				w.audits["job1"] = o.audit
				w.judge(o)
				if got := w.ledger.attempts["coherence-held"]; (got == 1) == armed {
					t.Errorf("coherence-held counted %d times", got)
				}
				if got := guardEnd(t, f, w); got != guardVote(armed) {
					t.Fatalf("revealed %q, want %q\n%s", got, guardVote(armed), f.read("tx.log"))
				}
			})
		}
	}
}

// An absent reveal is an abstention under every setting of the no-reveal policy; armed, the two settings that made
// it a vote still do, on a sealed jury and on a jury in the open.
func TestAnAbsentRevealNeverVotesInvalidUnlessArmed(t *testing.T) {
	for _, policy := range []struct{ name, value string }{
		{"DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0"}, {"DENDRA_JUDGE_TWOSTAGE_NOREVEAL", "1"},
	} {
		for _, armed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s armed %v", policy.name, armed), func(t *testing.T) {
				t.Setenv(policy.name, policy.value)
				absent := func(f *sealedFake) *judgeWorker {
					w := f.worker(t.TempDir())
					w.config.divergenceArmed = armed
					o := sealedObservation(10, 0)
					o.now = time.Now()
					w.audits["job1"] = o.audit
					// Two other miners' reveals arrived and this one's did not: the attributable absence of the two-stage policy.
					w.missing(o, false, map[string]int{"dm1other": 2}, map[string]int{"dm1primary": 1})
					return w
				}
				f := newSealedFake(t)
				f.set("height", 12)
				f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
				w := absent(f)
				if sealed := strings.Contains(f.read("tx.log"), "seal "); sealed != armed {
					t.Fatalf("sealed at once: %v\n%s", sealed, f.read("tx.log"))
				}
				if got := guardEnd(t, f, w); got != guardVote(armed) {
					t.Fatalf("revealed %q, want %q\n%s", got, guardVote(armed), f.read("tx.log"))
				}
				open := newSealedFake(t)
				open.set("height", 12)
				open.set("jury-0", `{"members":["dm1juror"],"anchored_height":"10"}`)
				open.set("block-10.json", `{"height":10,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"}]}]}`)
				absent(open)
				if posted := strings.Contains(open.read("tx.log"), "create-commit job1__verdict__dm1juror 0 0"); posted != armed {
					t.Fatalf("an invalid verdict posted in the open: %v\n%s", posted, open.read("tx.log"))
				}
			})
		}
	}
}

// The posting boundary: an invalid vote that reaches it unarmed leaves as an abstention, on a sealed jury, on a jury
// in the open, and on an open redo jury that votes by verdict.
func TestThePostingBoundaryHoldsAnInvalidVote(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 12)
	f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
	w := f.worker(t.TempDir())
	o := sealedObservation(10, 0)
	w.send(o, judgeFalse, false)
	if !o.audit.done || o.audit.vote != judgeUnknown {
		t.Errorf("the seat stays open after a held vote: %+v", o.audit)
	}
	if got := guardEnd(t, f, w); got != "abstain" {
		t.Errorf("revealed %q\n%s", got, f.read("tx.log"))
	}
	open := newSealedFake(t)
	open.set("height", 12)
	w = open.worker(t.TempDir())
	o = sealedObservation(0, 9)
	o.audit.redoVotes = true
	w.send(o, judgeFalse, false)
	if log := open.read("tx.log"); log != "" {
		t.Errorf("a held vote was posted in the open\n%s", log)
	}
}

// guardKept writes the record an earlier release of the kit left for one seat.
func guardKept(t *testing.T, dir string, s sealbox.Seat, vote int32, sent, confirmed bool) {
	t.Helper()
	box, err := sealbox.Open(filepath.Join(dir, "sealed-verdicts"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := box.Create(s, vote)
	if err == nil && sent {
		err = box.NoteRound(r, 1)
	}
	if err == nil && confirmed {
		err = box.Confirm(r, 1)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// An invalid vote an earlier release wrote and the chain has not confirmed is forgotten at the start: it is not
// sealed, and the seat is judged again (here to a valid vote) or answers with an abstention. Armed, it is sealed and
// revealed as it was written. A valid vote kept on disk is never touched.
func TestAnInvalidVoteKeptOnDiskIsNotSealedUnlessArmed(t *testing.T) {
	for _, sent := range []bool{false, true} {
		for _, again := range []string{"valid", "abstain"} {
			for _, armed := range []bool{false, true} {
				t.Run(fmt.Sprintf("seal sent %v then %s armed %v", sent, again, armed), func(t *testing.T) {
					f := newSealedFake(t)
					f.set("height", 12)
					f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
					dir := t.TempDir()
					w := f.worker(dir)
					w.config.divergenceArmed = armed
					guardKept(t, dir, w.seat("job1", sealbox.JuryAudit), sealbox.VoteInvalid, sent, false)
					if err := w.sealedDuties(sealedJobs); err != nil {
						t.Fatal(err)
					}
					if sealed := strings.Contains(f.read("tx.log"), "seal "); sealed != armed {
						t.Fatalf("the kept vote was sealed: %v\n%s", sealed, f.read("tx.log"))
					}
					o := sealedObservation(10, 0)
					w.audits["job1"] = o.audit
					if held := w.sealedHeld(o); held != armed {
						t.Fatalf("the seat reads as fixed: %v", held)
					}
					if again == "valid" {
						w.send(o, judgeTrue, false)
					} else {
						w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
					}
					want := again
					if armed {
						want = "invalid"
					}
					if got := guardEnd(t, f, w); got != want {
						t.Fatalf("revealed %q, want %q\n%s", got, want, f.read("tx.log"))
					}
				})
			}
		}
	}
	f := newSealedFake(t)
	f.set("height", 12)
	f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
	dir := t.TempDir()
	w := f.worker(dir)
	guardKept(t, dir, w.seat("job1", sealbox.JuryAudit), sealbox.VoteValid, false, false)
	others := []sealbox.Seat{{ChainID: "dendra-bench", JobID: "job1", MinerID: "dm1other", Jury: sealbox.JuryAudit},
		{ChainID: "dendra-other", JobID: "job1", MinerID: "dm1juror", Jury: sealbox.JuryAudit}}
	for _, s := range others {
		guardKept(t, dir, s, sealbox.VoteInvalid, false, false)
	}
	if got := guardEnd(t, f, w); got != "valid" {
		t.Fatalf("a valid vote kept on disk: revealed %q\n%s", got, f.read("tx.log"))
	}
	for _, s := range others {
		if r, err := w.sealed.box.Load(s); err != nil || r == nil {
			t.Errorf("the record of %+v, not this judge's, was dropped: %v", s, err)
		}
	}
}

// An invalid vote whose seal the chain already holds cannot be replaced: unarmed, its reveal is withheld, which
// costs this juror one unanswered seat where a reveal could cost the primary its stake. The record stays, and the
// other seats move. Armed, it is revealed.
func TestASealedInvalidVoteIsNotRevealedUnlessArmed(t *testing.T) {
	for _, armed := range []bool{false, true} {
		f := newSealedFake(t)
		dir := t.TempDir()
		f.set("height", 12)
		f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
		earlier := f.worker(dir)
		earlier.config.divergenceArmed = true
		earlier.send(sealedObservation(10, 0), judgeFalse, false)
		if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
			t.Fatalf("setup: no seal\n%s", f.read("tx.log"))
		}
		w := f.worker(dir)
		w.config.divergenceArmed = armed
		o := sealedObservation(10, 0)
		w.audits["job1"] = o.audit
		if !w.sealedHeld(o) {
			t.Error("the seat the chain holds a seal for reads as free")
		}
		want := ""
		if armed {
			want = "invalid"
		}
		if got := guardEnd(t, f, w); got != want {
			t.Errorf("armed %v: revealed %q, want %q\n%s", armed, got, want, f.read("tx.log"))
		}
		if revealed := strings.Contains(f.read("tx.log"), "reveal "); revealed != armed {
			t.Errorf("armed %v: a reveal was sent: %v\n%s", armed, revealed, f.read("tx.log"))
		}
	}
}

// An invalid vote sealed on one jury is not carried to a seat placed later on the job's other jury: that seat is
// judged again, or answers with an abstention. Armed, it is carried.
func TestAnInvalidVoteIsNotCarriedToANewSeatUnlessArmed(t *testing.T) {
	for _, armed := range []bool{false, true} {
		f := newSealedFake(t)
		dir := t.TempDir()
		f.set("height", 12)
		f.jury(true, 9, 1, 30, 40, "dm1juror", "dm1x")
		f.jury(false, 10, 1, 30, 40, "dm1juror", "dm1b")
		w := f.worker(dir)
		w.config.divergenceArmed = armed
		guardKept(t, dir, w.seat("job1", sealbox.JuryRedo), sealbox.VoteInvalid, true, true)
		o := sealedObservation(10, 9)
		w.sealHeldVote(o)
		if carried := strings.Contains(f.read("tx.log"), "seal job1 dm1juror audit"); carried != armed {
			t.Errorf("armed %v: carried %v\n%s", armed, carried, f.read("tx.log"))
		}
		if bare := w.sealedBare(o); bare == armed {
			t.Errorf("armed %v: the new seat reads as bare %v", armed, bare)
		}
	}
}

// An invalid audit verdict an earlier release posted in the open is not repeated on the job's open redo jury. The
// job is then done for this judge, and not tried again for ever. Armed, the same verdict is posted there.
func TestAnInvalidAuditVerdictOnChainIsNotRepeatedOnTheRedoJury(t *testing.T) {
	for _, armed := range []bool{false, true} {
		f, e := redoWorld(t)
		f.set("commit-job1__dm1primary", fmt.Sprintf(`{"commit":{"prompt_commit":"pc","result_commit":%q,"model_id":"text-a"}}`, strings.Repeat("ab", 32)))
		f.set("commit-job1__verdict__dm1juror", `{"commit":{"prompt_commit":"0","result_commit":"0","kind":"verdict"}}`)
		w := f.redoWorker(e, t.TempDir())
		w.config.divergenceArmed = armed
		o := redoObservation(redoPrompt)
		o.audit.onAudit = true
		w.judge(o)
		if posted := strings.Contains(f.read("tx.log"), "create-commit "); posted != armed {
			t.Errorf("armed %v: posted %v\n%s", armed, posted, f.read("tx.log"))
		}
		if !o.audit.done || (!armed && o.audit.tries != 0) {
			t.Errorf("armed %v: done %v after %d retries", armed, o.audit.done, o.audit.tries)
		}
	}
}
