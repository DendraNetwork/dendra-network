package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

type stages = map[string]int64

// counting gives a bench worker the tally that judgeWorker.start opens.
func counting(w *judgeWorker) *judgeWorker {
	w.ledger.tally = openJudgeTally(filepath.Join(w.dir, "judge-stages-"+w.chain.ID+".json"), w.chain.ChainID, time.Now())
	return w
}

// resolve tells the tally that the chain has resolved these jobs, as a pass does from its list.
func resolve(w *judgeWorker, ids ...string) {
	var jobs []judgeJob
	for _, id := range ids {
		jobs = append(jobs, judgeJob{id: id, resolved: true})
	}
	w.ledger.tally.close(jobs, time.Now())
}

func wantStages(t *testing.T, w *judgeWorker, valid, invalid, abstained, refused stages) {
	t.Helper()
	got := w.ledger.tally.snapshot()
	want := telemetry.JudgeOutcomes{Since: got.Since, Period: got.Period, Valid: valid, Invalid: invalid, Abstained: abstained, Refused: refused}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("counted %v\nwant    %v", got, want)
	}
}

// The three outcomes of a judgement, through the worker, on the job's answer and the judge's engine.
func TestAJudgementCountsOnceAtItsStage(t *testing.T) {
	for _, tc := range []struct {
		name, reading             string
		armed                     bool
		vote                      string
		valid, invalid, abstained stages
	}{
		{"valid", "YES", false, "valid", stages{"sc-valid": 1}, nil, nil},
		{"invalid", "NO", true, "invalid", nil, stages{"coherence": 1}, nil},
		{"abstained", "NO", false, "abstain", nil, nil, stages{"coherence-held": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := redoWorld(t)
			if err := os.Remove(filepath.Join(f.state, "jury-1")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DENDRA_STATUS_FILE", filepath.Join(t.TempDir(), "status.json"))
			f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
			e := &slowEngine{srv: httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/ps":
					fmt.Fprint(w, `{"models":[{"name":"judge-model:latest","context_length":4096},{"name":"work-model:latest","context_length":4096}]}`)
				case "/api/embed":
					chatModelCannotEmbed(w)
				case "/api/chat":
					fmt.Fprintf(w, `{"message":{"role":"assistant","content":%q},"prompt_eval_count":608,"eval_count":2,"done":true}`, tc.reading)
				case "/api/generate":
					fmt.Fprintf(w, `{"response":%q,"prompt_eval_count":8,"eval_count":5,"done":true}`, redoJurorAnswer)
				case "/req/job1__dm1primary":
					fmt.Fprint(w, `{"max_out": 90}`)
				default:
					http.NotFound(w, r)
				}
			}))}
			t.Cleanup(e.srv.Close)
			w := counting(f.slowWorker(e, t.TempDir()))
			w.config.divergenceArmed = tc.armed
			o := redoObservation(redoPrompt)
			o.audit.onAudit, o.audit.auditAt, o.audit.onRedo, o.audit.redoAt = true, 10, false, 0
			w.audits["job1"] = o.audit
			w.judge(o)
			if got := guardEnd(t, f, w); got != tc.vote {
				t.Fatalf("revealed %q, want %q\n%s", got, tc.vote, f.read("tx.log"))
			}
			wantStages(t, w, nil, nil, nil, nil) // nothing before the dispute is over: the vote is sealed until then
			resolve(w, "job1")
			resolve(w, "job1")
			wantStages(t, w, tc.valid, tc.invalid, tc.abstained, nil)
		})
	}
}

// An abstention the judge tries again counts at the stage it ended on, and not at all once a verdict replaced it.
func TestARetriedAbstentionCountsWhereItEnded(t *testing.T) {
	w := counting((&sealedFake{t: t, state: t.TempDir()}).worker(t.TempDir()))
	tally := w.ledger.tally
	tally.waits("a", "seat-placed")
	tally.waits("a", "judge-error")
	tally.waits("a", "seat-placed")
	tally.waits("b", "memory-guard")
	tally.verdict("b", judgeTrue, "sc-valid")
	tally.holds("b", sealbox.VoteValid)
	tally.waits("b", "gen-fail")
	tally.close([]judgeJob{{id: "a", disputed: true}, {id: "b"}}, time.Now())
	wantStages(t, w, nil, nil, nil, nil)
	resolve(w, "a", "b", "never-seen")
	wantStages(t, w, stages{"sc-valid": 1}, nil, stages{"judge-error": 1}, nil)
	tally.waits("a", "no-reveal") // its count is made
	tally.verdict("c", judgeTrue, "sc-valid")
	tally.waits("c", "no-reveal") // a judge that restarted before it posted that verdict finds no reveal any more
	resolve(w, "a", "c")
	wantStages(t, w, stages{"sc-valid": 1}, nil, stages{"judge-error": 1, "no-reveal": 1}, nil)
}

func TestAnAbsentRevealCountsAtNoReveal(t *testing.T) {
	t.Setenv("DENDRA_JUDGE_NOREVEAL_ABSTAIN", "0")
	for _, armed := range []bool{false, true} {
		f := newSealedFake(t)
		f.set("height", 12)
		f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
		w := counting(f.worker(t.TempDir()))
		w.config.divergenceArmed = armed
		o := sealedObservation(10, 0)
		o.now = time.Now()
		w.audits["job1"] = o.audit
		w.missing(o, false, map[string]int{"dm1other": 2}, map[string]int{"dm1primary": 1})
		resolve(w, "job1")
		if armed {
			wantStages(t, w, nil, stages{"no-reveal": 1}, nil, nil)
		} else {
			wantStages(t, w, nil, nil, stages{"no-reveal": 1}, nil)
		}
	}
}

// The votes turned down: by the chain at the simulation or in the block, and by the judge itself. Each is tried on
// several passes and by a judge that restarts, and counts once.
func TestARefusedVoteCountsOnceAtItsStage(t *testing.T) {
	passes := func(t *testing.T, f *sealedFake, w *judgeWorker, heights ...int) {
		t.Helper()
		for _, h := range heights {
			f.set("height", h)
			if err := w.sealedDuties(sealedJobs); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name, stage string
		run         func(*testing.T, *sealedFake, *judgeWorker)
	}{
		{"seal refused at the simulation", "seal", func(t *testing.T, f *sealedFake, w *judgeWorker) {
			f.set("commit_end", 5)
			w.send(sealedObservation(10, 0), judgeTrue, false)
			passes(t, f, w, 13, 14)
		}},
		{"seal failed in its block", "seal", func(t *testing.T, f *sealedFake, w *judgeWorker) {
			f.set("exec-fail-next-seal", 1)
			w.send(sealedObservation(10, 0), judgeTrue, false)
			passes(t, f, w, 13)
		}},
		{"reveal refused", "reveal", func(t *testing.T, f *sealedFake, w *judgeWorker) {
			w.send(sealedObservation(10, 0), judgeTrue, false)
			f.set("reveal_end", 5)
			passes(t, f, w, 21, 22)
		}},
		{"reveal phase missed", "reveal-expired", func(t *testing.T, f *sealedFake, w *judgeWorker) {
			w.send(sealedObservation(10, 0), judgeTrue, false)
			passes(t, f, w, 31, 32)
		}},
		{"seal of another vote on the chain", "seal-conflict", func(t *testing.T, f *sealedFake, w *judgeWorker) {
			guardKept(t, w.dir, w.seat("job1", sealbox.JuryAudit), sealbox.VoteAbstainAnswer, true, false)
			f.set("seal-job1-audit-dm1juror", "1 "+strings.Repeat("a", 64))
			passes(t, f, w, 12, 14, 21)
		}},
		{"invalid seal held by the guard", "seal-withheld", func(t *testing.T, f *sealedFake, w *judgeWorker) {
			w.config.divergenceArmed = true
			w.send(sealedObservation(10, 0), judgeFalse, false)
			w.config.divergenceArmed = false
			passes(t, f, w, 21, 22)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSealedFake(t)
			f.set("height", 12)
			f.jury(false, 10, 1, 20, 30, "dm1juror")
			w := counting(f.worker(t.TempDir()))
			tc.run(t, f, w)
			armed := w.config.divergenceArmed
			for range 3 {
				w = restarted(f, w)
				w.config.divergenceArmed = armed
				passes(t, f, w, 32)
			}
			wantStages(t, w, nil, nil, nil, nil)
			resolve(w, "job1")
			got := w.ledger.tally.snapshot().Refused
			if tc.stage != "reveal-expired" && got["reveal-expired"] == 1 {
				delete(got, "reveal-expired") // the seat was not opened either
			}
			if fmt.Sprint(got) != fmt.Sprint(stages{tc.stage: 1}) {
				t.Errorf("refused %v, want %s once", got, tc.stage)
			}
			// The record outlives the job where the list leaves out the resolved ones.
			before := fmt.Sprint(w.ledger.tally.snapshot())
			w = restarted(f, w)
			w.config.divergenceArmed = armed
			passes(t, f, w, 32)
			if after := fmt.Sprint(w.ledger.tally.snapshot()); after != before {
				t.Errorf("counted again after the count: %s, then %s", before, after)
			}
		})
	}
}

func TestOnlyARefusalByTheChainIsARefusedVote(t *testing.T) {
	for _, tc := range []struct {
		status, detail string
		want           bool
	}{
		{"refused", "out of gas (code=11, at block)", true},
		{"unconfirmed", "broadcast unreadable: Error: rpc error: code = Unknown desc = failed to execute message; message index: 0: kit below the floor", true},
		{"unconfirmed", "broadcast unreadable: Error: rpc error: code = Unknown desc = failed to execute message; message index: 0: index already set", false},
		{"unconfirmed", "connection reset by peer", false},
		{"unconfirmed", "broadcast accepted, inclusion not seen within the wait", false},
	} {
		if got := judgeVoteRefused(tc.status, tc.detail); got != tc.want {
			t.Errorf("%s, %q: %t, want %t", tc.status, tc.detail, got, tc.want)
		}
	}
}

// A verdict on a jury in the open that the chain refuses at the simulation keeps its text up to the counter.
func TestARefusedOpenVerdictIsCounted(t *testing.T) {
	fakeCLI(t, `case "$*" in *"create-commit"*) echo "Error: rpc error: code = Unknown desc = failed to execute message; message index: 0: kit below the floor: invalid request" >&2; exit 1 ;; esac
echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1`)
	w := counting((&sealedFake{t: t, state: t.TempDir()}).worker(t.TempDir()))
	for range 2 {
		status, detail := w.postVerdict("job1", judgeTrue)
		if status != "unconfirmed" || !judgeVoteRefused(status, detail) {
			t.Fatalf("read as %s: %q", status, detail)
		}
	}
	w.send(sealedObservation(0, 0), judgeTrue, false)
	w.send(sealedObservation(0, 0), judgeTrue, false)
	resolve(w, "job1")
	wantStages(t, w, nil, nil, nil, stages{"verdict": 1})
}

func TestTheCountsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "judge-stages-dm1juror.json")
	began := time.Now().Add(-time.Hour)
	first := openJudgeTally(path, "dendra-bench", began)
	stop := first.keep()
	first.verdict("job-5550001", judgeTrue, "sc-valid")
	first.refused("job-5550001", "reveal")
	first.waits("job-5550002", "gen-fail")
	first.close([]judgeJob{{id: "job-5550001", resolved: true}, {id: "job-5550002", resolved: true}}, time.Now())
	first.verdict("job-5550003", judgeTrue, "sc-valid")
	stop()
	second := openJudgeTally(path, "dendra-bench", time.Now())
	if want := first.snapshot(); !reflect.DeepEqual(second.snapshot(), want) || want.Since != began.Unix() ||
		want.Valid["sc-valid"] != 1 || want.Abstained["gen-fail"] != 1 || want.Refused["reveal"] != 1 {
		t.Fatalf("restarted with %+v, want %+v", second.snapshot(), want)
	}
	second.close([]judgeJob{{id: "job-5550001", resolved: true}, {id: "job-5550003", resolved: true}}, time.Now())
	if got := second.snapshot().Valid["sc-valid"]; got != 2 {
		t.Fatalf("%d valid after the restart, want 2", got)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatalf("the file is open to others: %v %v", st.Mode(), err)
	}
}

// A file that cannot be taken up starts a new period, dated now, and the judge goes on.
func TestUnusableCountsStartAgainFromNow(t *testing.T) {
	now := time.Now()
	const period = `"period":"0123456789abcdef0123456789abcdef"`
	usable := filepath.Join(t.TempDir(), "usable.json")
	if err := os.WriteFile(usable, []byte(`{"schema":1,"network":"dendra-bench","counts":{"since":1700000000,`+period+`,"valid":{"sc-valid":9}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := openJudgeTally(usable, "dendra-bench", now).snapshot(); got.Valid["sc-valid"] != 9 {
		t.Fatalf("a file as the judge writes it was not taken up: %+v", got)
	}
	for name, content := range map[string]string{
		"truncated":        `{"schema":1,"network":"dendra-bench","counts":{"since":17`,
		"another network":  `{"schema":1,"network":"dendra-other","counts":{"since":1700000000,` + period + `,"valid":{"sc-valid":9}}}`,
		"a later schema":   `{"schema":2,"network":"dendra-bench","counts":{"since":1700000000,` + period + `,"valid":{"sc-valid":9}}}`,
		"from the future":  fmt.Sprintf(`{"schema":1,"network":"dendra-bench","counts":{"since":%d,%s}}`, now.Unix()+86400, period),
		"without a period": `{"schema":1,"network":"dendra-bench","counts":{"since":1700000000,"valid":{"sc-valid":9}}}`,
		"too large": `{"schema":1,"network":"dendra-bench","counts":{"since":1700000000,` + period + `,"valid":{"sc-valid":9}}}` +
			strings.Repeat(" ", judgeTallySize),
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "judge-stages-dm1juror.json")
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			tally := openJudgeTally(path, "dendra-bench", now)
			if got := tally.snapshot(); got.Since != now.Unix() || got.Valid != nil {
				t.Fatalf("started with %+v", got)
			}
			tally.keep()()
			if again, err := readJudgeTally(path, "dendra-bench", now); err != nil || again.Counts.Since != now.Unix() {
				t.Fatalf("the new start was not written: %+v %v", again, err)
			}
		})
	}
}

// The counts are given no place to be written, or none at all: the seat's vote and the transactions are the same.
func TestAnUnwritableCountChangesNoVerdict(t *testing.T) {
	var logs []string
	for _, tally := range []string{"none", "written", "unwritable"} {
		f := newSealedFake(t)
		f.set("height", 12)
		f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
		w := f.worker(t.TempDir())
		stop := func() {}
		if tally != "none" {
			path := filepath.Join(w.dir, "judge-stages-dm1juror.json")
			if tally == "unwritable" {
				blocked := filepath.Join(t.TempDir(), "a-file")
				if err := os.WriteFile(blocked, nil, 0600); err != nil {
					t.Fatal(err)
				}
				path = filepath.Join(blocked, "judge-stages-dm1juror.json")
			}
			w.ledger.tally = openJudgeTally(path, w.chain.ChainID, time.Now())
			stop = w.ledger.tally.keep()
		}
		o := sealedObservation(10, 0)
		w.audits["job1"] = o.audit
		w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
		w.ledger.tally.verdict("job1", judgeTrue, "sc-valid")
		w.send(o, judgeTrue, false)
		if got := guardEnd(t, f, w); got != "valid" {
			t.Fatalf("%s: revealed %q\n%s", tally, got, f.read("tx.log"))
		}
		stop()
		if tally == "unwritable" {
			resolve(w, "job1")
			wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)
		}
		logs = append(logs, strconv.Itoa(strings.Count(f.read("tx.log"), "seal "))+"/"+strconv.Itoa(strings.Count(f.read("tx.log"), "reveal ")))
	}
	if logs[0] != logs[1] || logs[0] != logs[2] {
		t.Fatalf("seals and reveals differ with the counts: %v", logs)
	}
}

// Counting never waits for the writer, which here never runs, and the judge's notes are bounded: the
// audit that leaves them is counted.
func TestCountingDoesNotWaitForTheWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "judge-stages-dm1juror.json")
	tally := openJudgeTally(path, "dendra-bench", time.Now())
	began := time.Now()
	for i := range 3 * judgeTallyJobs {
		id := strconv.Itoa(i)
		tally.waits(id, "gen-fail")
		tally.verdict(id, judgeTrue, "sc-valid")
		tally.refused(id, "seal")
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Fatalf("counting without a writer took %s", took)
	}
	if len(tally.audits) != judgeTallyJobs {
		t.Fatalf("the judge keeps %d notes, want %d", len(tally.audits), judgeTallyJobs)
	}
	if got := tally.snapshot(); got.Valid["sc-valid"] != 2*judgeTallyJobs || got.Refused["seal"] != 2*judgeTallyJobs {
		t.Fatalf("counted %+v", got)
	}
	raw, err := json.Marshal(tally.file())
	if err != nil || len(raw) > judgeTallySize {
		t.Fatalf("%d notes take %d bytes, and the judge reads back %d at most (%v)", judgeTallyJobs, len(raw), judgeTallySize, err)
	}
}

// The probe answers the kind with the counts alone, and the report it makes is one the collector takes.
func TestTheProbeSendsOnlyNumbersAndStages(t *testing.T) {
	tally := openJudgeTally(filepath.Join(t.TempDir(), "counts.json"), "dendra-bench", time.Now().Add(-time.Minute))
	tally.verdict("job-5550001", judgeTrue, "sc-valid")
	tally.verdict("job-5550002", judgeFalse, "a stage of a later kit")
	tally.close([]judgeJob{{id: "job-5550001", resolved: true}, {id: "job-5550002", resolved: true}}, time.Now())
	tally.verdict("job-5550003", judgeFalse, "coherence") // still under dispute
	p := (processProbe{judge: true, stages: tally.snapshot}).collect(context.Background(), telemetry.JudgeStages)
	q, err := telemetry.OpenQueue(t.TempDir(), telemetry.Judge)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	r, err := q.Stamp(telemetry.Scope{Network: "dendra-bench", Genesis: strings.Repeat("a", 64)}, telemetry.JudgeStages, time.Now(), p)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]map[string]any
	if err := json.Unmarshal(r.Body, &body); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(body["judging"]["valid"], body["judging"]["invalid"], len(body), len(body["judging"])); got != "map[sc-valid:1] map[other:1] 1 4" ||
		strings.Contains(string(r.Body), "555000") { // of the three job ids; the period is drawn at random, in hexadecimal
		t.Fatalf("the report holds %s\n%s", got, r.Body)
	}
}

// Every stage the judge can end on has its own name in the telemetry list, so none falls into "other" unseen.
func TestEveryJudgeStageHasACounter(t *testing.T) {
	files, err := filepath.Glob("judge*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	set := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		tree, err := parser.ParseFile(set, file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		note := func(e ast.Expr) {
			if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if s, err := strconv.Unquote(lit.Value); err == nil && s != "" {
					found[s] = set.Position(lit.Pos()).String()
				}
			}
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				name := ""
				switch f := n.Fun.(type) {
				case *ast.Ident:
					name = f.Name
				case *ast.SelectorExpr:
					name = f.Sel.Name
				}
				at, listed := map[string]int{"result": 1, "stop": 0, "abstain": 1, "noteAbstention": 1, "waits": 1, "verdict": 2, "refused": 1}[name]
				if listed && at < len(n.Args) {
					note(n.Args[at])
				}
			case *ast.CompositeLit:
				if name, ok := n.Type.(*ast.Ident); ok && name.Name == "judgeHold" && len(n.Elts) > 0 {
					note(n.Elts[0])
				}
			case *ast.KeyValueExpr:
				if key, ok := n.Key.(*ast.Ident); ok && key.Name == "Stage" {
					note(n.Value)
				}
			case *ast.AssignStmt:
				for i, left := range n.Lhs {
					name := ""
					switch left := left.(type) {
					case *ast.Ident:
						name = left.Name
					case *ast.SelectorExpr:
						name = left.Sel.Name
					}
					if strings.EqualFold(name, "stage") && len(n.Rhs) == len(n.Lhs) {
						note(n.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				if n.Names[0].Name == "judgeSplitUnmatched" {
					note(n.Values[0])
				}
			case *ast.FuncDecl:
				last := map[string]bool{"judgeAnchor": true, "judgeDivergence": true, "judgeErrorStage": true}
				if last[n.Name.Name] {
					ast.Inspect(n, func(n ast.Node) bool {
						if r, ok := n.(*ast.ReturnStmt); ok && len(r.Results) > 0 {
							note(r.Results[len(r.Results)-1])
						}
						return true
					})
				}
			}
			return true
		})
	}
	for _, stage := range []string{"sc-valid", "slash", "context-full", "memory-guard", "answer-unbound", "coherence-held", "judge-error", "reveal-expired", "sc-diverge", "relay-unreadable"} {
		if found[stage] == "" {
			t.Errorf("the reading of the judge's source misses the stage %q", stage)
		}
	}
	for stage, at := range found {
		if telemetry.JudgeStage(stage) != stage {
			t.Errorf("%s: the stage %q is counted as %q; add it to internal/telemetry/judge.go and report.schema.json", at, stage, telemetry.JudgeOtherStage)
		}
	}
	t.Logf("%d stages read in the judge's source", len(found))
}

func TestARefusalAfterTheCountIsAddedOnce(t *testing.T) {
	tally := openJudgeTally(filepath.Join(t.TempDir(), "stages.json"), "dendra-bench", time.Now())
	tally.verdict("job1", judgeTrue, "sc-valid")
	tally.holds("job1", sealbox.VoteValid)
	tally.close([]judgeJob{{id: "job1", resolved: true}}, time.Now())
	for range 3 {
		tally.refused("job1", "reveal")
	}
	tally.close([]judgeJob{{id: "job1", resolved: true}}, time.Now())
	got := tally.snapshot()
	if fmt.Sprint(got.Refused) != fmt.Sprint(stages{"reveal": 1}) || fmt.Sprint(got.Valid) != fmt.Sprint(stages{"sc-valid": 1}) {
		t.Fatalf("refused %v and valid %v, want one of each", got.Refused, got.Valid)
	}
}

func TestAnAbstentionDoesNotReplaceAVerdictTheSeatHolds(t *testing.T) {
	for _, vote := range []int32{sealbox.VoteAbstain, sealbox.VoteAbstainAnswer} {
		tally := openJudgeTally(filepath.Join(t.TempDir(), "stages.json"), "dendra-bench", time.Now())
		tally.verdict("job1", judgeTrue, "sc-valid")
		tally.holds("job1", sealbox.VoteValid)
		tally.holds("job1", vote)
		tally.close([]judgeJob{{id: "job1", resolved: true}}, time.Now())
		if got := tally.snapshot(); fmt.Sprint(got.Valid) != fmt.Sprint(stages{"sc-valid": 1}) || got.Abstained != nil {
			t.Fatalf("vote %d after a valid one: valid %v, abstained %v", vote, got.Valid, got.Abstained)
		}
	}
}

func TestALinkIsNotReadAsTheCounts(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "elsewhere.json"), filepath.Join(dir, "stages.json")
	body := `{"schema":1,"network":"dendra-bench","counts":{"since":1700000000,"period":"0123456789abcdef0123456789abcdef","valid":{"sc-valid":9}}}`
	if err := os.WriteFile(target, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if got := openJudgeTally(link, "dendra-bench", time.Now()).snapshot(); got.Valid != nil {
		t.Fatalf("the counts were read through a link: %v", got.Valid)
	}
}

func TestRoomIsMadeFromTheCountedAuditsFirst(t *testing.T) {
	tally := openJudgeTally(filepath.Join(t.TempDir(), "stages.json"), "dendra-bench", time.Now())
	tally.audits["waiting"] = judgeTallyAudit{At: 1, Abstained: "no-reveal"}
	for i := 1; i < judgeTallyJobs; i++ {
		tally.audits[fmt.Sprint("job", i)] = judgeTallyAudit{At: int64(1 + i), Counted: true}
	}
	tally.waits("newest", "gen-fail")
	_, waiting := tally.audits["waiting"]
	_, oldest := tally.audits["job1"]
	if !waiting || oldest || len(tally.audits) != judgeTallyJobs || tally.snapshot().Abstained != nil {
		t.Fatalf("waiting kept: %v, oldest counted kept: %v, %d notes, abstained %v", waiting, oldest, len(tally.audits), tally.snapshot().Abstained)
	}
}
