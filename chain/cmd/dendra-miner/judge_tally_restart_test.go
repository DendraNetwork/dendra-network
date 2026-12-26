package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// restarted is the same judge in a new process: its files are all it keeps.
func restarted(f *sealedFake, w *judgeWorker) *judgeWorker {
	w.ledger.tally.keep()() // the last write
	return counting(f.worker(w.dir))
}

// openJury anchors an audit jury that votes in the open.
func openJury(f *sealedFake) {
	f.set("height", 12)
	f.set("jury-0", `{"members":["dm1juror"],"anchored_height":"10"}`)
	f.set("block-10.json", `{"height":10,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"}]}]}`)
}

const resolvedJob = `{"job_id":"job1","miner_id":"dm1primary","state":"open+paid+optimistic+disputed+resolved+vindicated+quorum"}`

// A verdict on a jury in the open, then a judge that restarts during the dispute and finds its answer on the chain. With
// its notes the audit counts once, as it was judged; without them nothing says how it was judged, and it counts nowhere.
func TestAnAnsweredOpenSeatIsNotCountedAgainAfterARestart(t *testing.T) {
	for _, kept := range []bool{true, false} {
		f := newSealedFake(t)
		openJury(f)
		w := counting(f.worker(t.TempDir()))
		o := sealedObservation(10, 0)
		w.ledger.tally.verdict("job1", judgeTrue, "sc-valid")
		w.send(o, judgeTrue, false)
		for range 2 {
			w = restarted(f, w)
			if !kept {
				w.dir = t.TempDir()
				w = counting(w)
			}
			n := judgeObservation{judgeJob: o.judgeJob, audit: &judgeAudit{}}
			w.audits["job1"] = n.audit
			w.watchSeats(n, time.Now())
			w.judge(n)
			if !n.audit.done {
				t.Fatal("the judge did not find its verdict on the chain")
			}
		}
		resolve(w, "job1")
		if kept {
			wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)
		} else {
			wantStages(t, w, nil, nil, nil, nil)
		}
	}
}

// The same on a sealed jury, through whole passes: the relay does not answer after the restart, then the job is
// resolved, listed as such or left out of the seats and read alone.
func TestASealedVerdictIsNotCountedAgainAfterARestart(t *testing.T) {
	for _, kept := range []bool{true, false} {
		for _, listed := range []bool{true, false} {
			f := reviewFake(t)
			f.set("height", 12)
			f.jury(false, 10, 1, 20, 30, "dm1juror")
			w := counting(f.worker(t.TempDir()))
			w.ledger.tally.verdict("job1", judgeTrue, "sc-valid")
			w.send(sealedObservation(10, 0), judgeTrue, false)
			w = restarted(f, w)
			if !kept {
				w.ledger.tally = openJudgeTally(filepath.Join(t.TempDir(), "new.json"), w.chain.ChainID, time.Now())
			}
			w.options.epoch, w.options.grace = 600, 1
			w.relay = judgeTestHTTP(t, func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(http.StatusServiceUnavailable) })
			reviewPasses(t, f, w, 12, 21)
			if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
				t.Fatalf("revealed %q\n%s", got, f.read("tx.log"))
			}
			if listed {
				f.set("list-job", `{"job":[`+resolvedJob+`],"pagination":{}}`)
			} else {
				f.set("seats", `{"height":"31","seats":[]}`)
				f.set("job-job1", `{"job":`+resolvedJob+`}`)
				w.seatsOff = time.Time{}
			}
			reviewPasses(t, f, w, 31, 32)
			if kept {
				wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)
			} else {
				wantStages(t, w, nil, nil, nil, nil)
			}
		}
	}
}

// A retried abstention sealed at its deadline, beside a judgement that then ends on a verdict: the seat answers
// an abstention, and that is what counts. A second jury of the same job that takes the verdict counts it.
func TestASeatThatAnsweredAbstainCountsAsAnAbstention(t *testing.T) {
	for _, redo := range []bool{false, true} {
		f := newSealedFake(t)
		f.set("height", 12)
		f.jury(false, 10, 1, 20, 30, "dm1juror")
		w := counting(f.worker(t.TempDir()))
		o := sealedObservation(10, 0)
		w.audits["job1"] = o.audit
		w.abstain(o, "gen-fail", "", true)
		f.set("height", 18)
		w.sealedAbstentions(sealedJobs) // as whileEngine does during a long judgement
		if err := w.sealedDuties(sealedJobs); err != nil {
			t.Fatal(err)
		}
		if redo {
			f.jury(true, 11, 1, 20, 30, "dm1juror")
			o.audit.onRedo, o.audit.redoAt = true, 11
		}
		w.ledger.tally.verdict("job1", judgeTrue, "sc-valid")
		w.send(o, judgeTrue, false)
		w.ledger.tally.waits("job1", "relay-unreadable")
		f.set("height", 21)
		if err := w.sealedDuties(sealedJobs); err != nil {
			t.Fatal(err)
		}
		if got := f.read("revealed-job1-audit-dm1juror"); got != "abstain" {
			t.Fatalf("revealed %q\n%s", got, f.read("tx.log"))
		}
		resolve(w, "job1")
		if redo {
			if got := f.read("revealed-job1-redo-dm1juror"); got != "valid" {
				t.Fatalf("the redo seat revealed %q\n%s", got, f.read("tx.log"))
			}
			wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)
		} else {
			wantStages(t, w, nil, nil, stages{"gen-fail": 1}, nil)
		}
	}
}

// An invalid vote an earlier run wrote and never sent is discarded once the guard is no longer armed; the audit then
// counts as it is judged again.
func TestADiscardedVoteIsNotCounted(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 12)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := counting(f.worker(t.TempDir()))
	guardKept(t, w.dir, w.seat("job1", sealbox.JuryAudit), sealbox.VoteInvalid, false, false)
	w.ledger.tally.verdict("job1", judgeFalse, "coherence")
	w.ledger.tally.holds("job1", sealbox.VoteInvalid)
	w = restarted(f, w)
	o := sealedObservation(10, 0)
	w.audits["job1"] = o.audit
	if _, err := w.sealedBox(); err != nil {
		t.Fatal(err)
	}
	w.abstain(o, "coherence-held", "", false)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	resolve(w, "job1")
	wantStages(t, w, nil, nil, stages{"coherence-held": 1}, nil)
}

// A list that leaves out a live dispute counts nothing: the chain is asked about the job, once in ten minutes, and only
// its word that the job is resolved counts it.
func TestAListWithoutTheJobCountsNothing(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 12)
	w := counting(f.worker(t.TempDir()))
	tally := w.ledger.tally
	tally.waits("job1", "gen-fail")
	asks := func() int { return strings.Count(f.read("calls.log"), "query jobs get-job") }
	next := func() {
		clear(tally.ask)
		w.closeCounts(nil)
	}
	w.closeCounts([]judgeJob{{id: "job1", disputed: true}})
	w.closeCounts([]judgeJob{{id: "job1"}})
	if asks() != 0 {
		t.Fatal("the chain was asked about a job it had just listed")
	}
	w.closeCounts(nil) // the node does not know the job yet
	w.closeCounts(nil)
	if asks() != 1 {
		t.Fatalf("the chain was asked %d times about one job, want once", asks())
	}
	for _, row := range []string{
		`{"job":{"job_id":"job1","miner_id":"dm1primary","state":"open+paid"}}`,
		`{"job":{"job_id":"job1","miner_id":"dm1primary","state":"open+paid+disputed"}}`,
		`{"job":{"job_id":"job2","miner_id":"dm1primary","state":"open+disputed+resolved"}}`,
		`{}`,
	} {
		f.set("job-job1", row)
		next()
	}
	f.set("job-err", "")
	next()
	wantStages(t, w, nil, nil, nil, nil)
	if err := os.Remove(filepath.Join(f.state, "job-err")); err != nil {
		t.Fatal(err)
	}
	tally.verdict("job1", judgeTrue, "sc-valid")
	f.set("job-job1", `{"job":`+resolvedJob+`}`)
	next()
	wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)

	tally.waits("job9", "no-reveal")
	tally.audits["job9"] = judgeTallyAudit{At: time.Now().Add(-judgeTallyGone).Unix(), Abstained: "no-reveal"}
	next() // the chain has pruned it
	wantStages(t, w, stages{"sc-valid": 1}, nil, stages{"no-reveal": 1}, nil)
}

// What is sent stands apart from what is counted meanwhile.
func TestASnapshotDoesNotChange(t *testing.T) {
	w := counting((&sealedFake{t: t, state: t.TempDir()}).worker(t.TempDir()))
	count := func(id string) {
		w.ledger.tally.verdict(id, judgeTrue, "sc-valid")
		resolve(w, id)
	}
	count("a")
	sent, file := w.ledger.tally.snapshot(), w.ledger.tally.file()
	count("b")
	if sent.Valid["sc-valid"] != 1 || file.Counts.Valid["sc-valid"] != 1 || len(file.Audits) != 1 {
		t.Fatalf("the snapshot moved to %+v and the file to %+v", sent, file)
	}
}

// A judge opened as the verbs open it, from its settings to its files: the first run finds no reveal, the second finds
// the job resolved. Each identity of the folder has its own counts.
func TestAnOpenedJudgeKeepsItsCounts(t *testing.T) {
	f := reviewFake(t)
	t.Cleanup(func() { chaincli.Use(nil) }) // openJudge keeps the program of this test, which goes away with it
	f.set("height", 12)
	openJury(f)
	f.set("jury-0", `{"members":["dm1juror","dm1other"],"anchored_height":"10"}`)
	engine := judgeTestHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"models":[{"name":"judge-model:latest"},{"name":"work-model:latest"}]}`)
	})
	dir := t.TempDir()
	for name, value := range map[string]string{"DENDRA_CHAIN_ID": "dendra-bench", "DENDRA_NODE": f.node, "DENDRA_KEYRING_BACKEND": "test",
		"DENDRA_KEYRING_DIR": dir, "DENDRA_MINER_PASSPHRASE": "", "DENDRA_JUDGE_ENDPOINT": engine, "OLLAMA_ENDPOINT": engine,
		"OLLAMA_MODEL": "work-model", "DENDRA_PUBLIC": "", "DENDRA_JUDGE_BACKEND": "", "DENDRA_MODEL_ID": "", "DENDRA_HOME": ""} {
		t.Setenv(name, value)
	}
	for _, id := range []string{"dm1juror", "dm1other"} {
		if err := os.WriteFile(filepath.Join(dir, id+".sk"), []byte(strings.Repeat("k", 32)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	relay := absentRevealRelay(t)
	run := func(id string) {
		t.Helper()
		w, err := openJudge(id, relay, dir, judgeOptions{model: "judge-model", grace: 1, epoch: 600})
		if err != nil {
			t.Fatal(err)
		}
		w.serving = judgeServing{} // no model registry on this chain
		if err := w.pass(); err != nil {
			t.Fatal(err)
		}
		w.close()
		if w.sk[0] != 0 {
			t.Fatal("a closed judge keeps its encryption key")
		}
	}
	counted := func(id string) (doc judgeTallyFile) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, "judge-stages-"+id+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	run("dm1juror")
	if doc := counted("dm1juror"); doc.Audits["job1"].Abstained != "no-reveal" || doc.Counts.Abstained != nil {
		t.Fatalf("after the first run the file holds %+v", doc)
	}
	f.set("list-job", `{"job":[`+resolvedJob+`],"pagination":{}}`)
	run("dm1other")
	run("dm1juror")
	if doc := counted("dm1juror"); doc.Counts.Abstained["no-reveal"] != 1 {
		t.Fatalf("after the second run the file holds %+v", doc)
	}
	if doc := counted("dm1other"); doc.Counts.Abstained != nil || doc.Network != "dendra-bench" {
		t.Fatalf("a judge that judged nothing holds %+v", doc)
	}
}

// Both verbs that open a judge close it, which writes the last counts, and start its telemetry.
func TestEveryJudgeIsClosedAndReports(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	opened := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		tree, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		calls := map[string]int{}
		name := func(e ast.Expr) string {
			switch f := e.(type) {
			case *ast.Ident:
				return f.Name
			case *ast.SelectorExpr:
				if x, ok := f.X.(*ast.Ident); ok {
					return x.Name + "." + f.Sel.Name
				}
			}
			return ""
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if name(n.Fun) == "openJudge" {
					calls["open"]++
				}
			case *ast.DeferStmt:
				if name(n.Call.Fun) == "w.close" {
					calls["close"]++
				}
				if inner, ok := n.Call.Fun.(*ast.CallExpr); ok && name(inner.Fun) == "startJudgeTelemetry" {
					calls["telemetry"]++
				}
			}
			return true
		})
		opened += calls["open"]
		if calls["open"] != calls["close"] || calls["open"] != calls["telemetry"] {
			t.Errorf("%s opens %d judge(s), defers close %d time(s) and telemetry %d time(s)", file, calls["open"], calls["close"], calls["telemetry"])
		}
	}
	if opened != 2 {
		t.Errorf("found %d places that open a judge, want the run and judge verbs", opened)
	}
}

// The judge's telemetry sends the counts of its own tally, and nothing about an audit still under dispute.
func TestTheJudgeSendsItsCounts(t *testing.T) {
	got := make(chan telemetry.Report, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		report, err := telemetry.DecodeReport(raw)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, `{"ack":"%x"}`, report.Fingerprint())
		if report.Kind == telemetry.JudgeStages {
			got <- report
		}
	}))
	defer server.Close()
	t.Setenv("DENDRA_TELEMETRY_STATUS_DIR", t.TempDir())
	t.Setenv("DENDRA_TELEMETRY_MACHINE_DIR", "")
	w := counting((&sealedFake{t: t, state: t.TempDir(), node: "http://127.0.0.1:9"}).worker(t.TempDir()))
	w.ledger.tally.verdict("job1", judgeTrue, "sc-valid")
	resolve(w, "job1")
	w.ledger.tally.verdict("job2", judgeFalse, "coherence")
	n := &config.Network{ChainID: w.chain.ChainID, GenesisSHA256: strings.Repeat("a", 64), HWReportURL: server.URL}
	defer startJudgeTelemetry(t.Context(), n, w, func(s string) { t.Log(s) })()
	select {
	case r := <-got:
		p, err := r.Payload()
		if err == nil && p.Judging == nil {
			err = errors.New("no counts")
		}
		if err != nil {
			t.Fatal(err)
		}
		if want := w.ledger.tally.snapshot(); fmt.Sprint(*p.Judging) != fmt.Sprint(want) || p.Judging.Valid["sc-valid"] != 1 || p.Judging.Invalid != nil {
			t.Fatalf("the collector received %+v, want %+v", *p.Judging, want)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no counts reached the collector in 30 s")
	}
}
