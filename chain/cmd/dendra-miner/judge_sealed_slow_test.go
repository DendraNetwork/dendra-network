package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgeseat"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
)

// The sealed duties beside a slow engine call (sealed judge review C3). One judgement makes several engine calls,
// a generation alone up to judgeReferenceTimeout (600 s by default), and the mainnet's reveal phase lasts 60 blocks,
// about 300 s: the seals, reveals and seats of the pass under way move while an engine call runs
// (judgeWorker.whileEngine), not only at the end of the pass.

// slowEngine is an Ollama and a relay whose first call to one path waits until the bench lets it answer. loaded:
// the judge model is in memory (/api/ps lists it); otherwise the judge loads it with an empty generation.
type slowEngine struct {
	srv           *httptest.Server
	entered, gate chan struct{}
	once          sync.Once
}

func newSlowEngine(t *testing.T, block string, loaded bool) *slowEngine {
	e := &slowEngine{entered: make(chan struct{}), gate: make(chan struct{})}
	var first, listed atomic.Bool
	listed.Store(loaded)
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == block && first.CompareAndSwap(false, true) {
			close(e.entered)
			<-e.gate
		}
		switch r.URL.Path {
		case "/api/ps":
			if listed.Load() {
				_, _ = w.Write([]byte(`{"models":[{"name":"judge-model:latest","context_length":4096}]}`))
			} else {
				_, _ = w.Write([]byte(`{"models":[]}`))
			}
		case "/api/generate":
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Model == "judge-model" {
				listed.Store(true)
			}
			_, _ = fmt.Fprintf(w, `{"response": %q, "prompt_eval_count": 3, "eval_count": 5, "done": true}`, redoJurorAnswer)
		case "/api/embed":
			chatModelCannotEmbed(w)
		case "/api/chat":
			_, _ = w.Write([]byte(`{"message":{"content":"YES"},"prompt_eval_count":7}`))
		case "/req/job1__dm1primary":
			_, _ = w.Write([]byte(`{"max_out": 90}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() { e.release(); e.srv.Close() })
	return e
}

func (e *slowEngine) release() { e.once.Do(func() { close(e.gate) }) }

// duringTheCall, once the slow call waits, moves the chain to height `to`, waits a few seconds at most for the fake
// chain's file `want`, moves the chain to `after` (the phase is over) and lets the call answer.
func duringTheCall(t *testing.T, f *sealedFake, e *slowEngine, to, after int, want string) {
	set := func(h int) {
		if err := os.WriteFile(filepath.Join(f.state, "height"), []byte(fmt.Sprint(h)), 0600); err != nil {
			t.Error(err)
		}
	}
	go func() {
		defer e.release()
		select {
		case <-e.entered:
		case <-time.After(20 * time.Second):
			t.Error("the slow engine call never came")
			return
		}
		set(to)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && f.read(want) == ""; {
			time.Sleep(10 * time.Millisecond)
		}
		set(after)
	}()
}

func (f *sealedFake) slowWorker(e *slowEngine, dir string) *judgeWorker {
	w := f.worker(dir)
	w.relay = e.srv.URL
	w.config = defaultJudgeConfig() // the stages the kit runs, whose chat calls reach the judge's engine
	w.engine.endpoint, w.engine.model, w.engine.timeout = e.srv.URL, "judge-model", 30*time.Second
	w.engine.reference = engine{Name: "ollama", Endpoint: e.srv.URL, Model: "work-model", EmbedMode: "hash"}
	w.sealed.every = 10 * time.Millisecond
	return w
}

// The judge re-executes a job on the work engine for its open redo jury (one generation) while the reveal phase of
// its sealed audit seat opens and closes: the reveal is not missed.
func TestSealedRevealIsNotMissedBehindASlowReexecution(t *testing.T) {
	f, _ := redoWorld(t)
	f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1b")
	e := newSlowEngine(t, "/api/generate", true)
	w := f.slowWorker(e, t.TempDir())
	o := redoObservation(redoPrompt)
	o.audit.onAudit, o.audit.auditAt = true, 10
	w.audits["job1"] = o.audit
	if _, _, err := w.sendSealedVote(o, sealbox.VoteValid, nil); err != nil || !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("setup: no audit seal (%v)\n%s", err, f.read("tx.log"))
	}
	duringTheCall(t, f, e, 21, 31, "revealed-job1-audit-dm1juror")
	w.judgeEach([]judgeObservation{o}, sealedJobs, w.judge)
	if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
		t.Fatalf("the reveal phase passed behind the re-execution: revealed %q\n%s", got, f.read("tx.log"))
	}
	if !strings.Contains(f.read("tx.log"), "create-commit job1__redo__dm1juror") {
		t.Fatalf("the re-execution did not complete\n%s", f.read("tx.log"))
	}
}

// judgeRoom gives the judge room to load its model: the daemon's memory decision, and the memory beside the warm cache.
func judgeRoom(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte("MemAvailable: 8388608 kB\nActive(file): 1048576 kB\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DENDRA_MEMWATCH_PROC_ROOT", root)
	old := judgeMemoryChannel
	t.Cleanup(func() { judgeMemoryChannel = old })
	judgeMemoryChannel = &judgeseat.Memory{}
	if err := judgeMemoryChannel.Publish(map[string]any{"at": time.Now().Unix(), "mode": "on-demand",
		"footprint_mb": int64(100), "footprint_source": "declared"}); err != nil {
		t.Fatal(err)
	}
}

// The judge judges a job's audit seat on an open jury, its model's load or its judgement slow, while the reveal
// phase of its sealed redo seat on the same job opens and closes: the reveal is not missed, and what the load
// measured reaches the judge's ledger.
func TestSealedRevealIsNotMissedBehindASlowJudgement(t *testing.T) {
	for _, k := range []struct {
		name, block string
		loaded      bool
	}{{"load", "/api/generate", false}, {"judgement", "/api/chat", true}} {
		t.Run(k.name, func(t *testing.T) {
			f, _ := redoWorld(t)
			t.Setenv("DENDRA_STATUS_FILE", filepath.Join(t.TempDir(), "status.json"))
			if !k.loaded {
				judgeRoom(t)
			}
			f.set("height", 10)
			f.set("jury-0", `{"members":["dm1juror"],"anchored_height":"8"}`)
			f.set("block-8.json", `{"height":8,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"},{"key":"committee","value":"dm1juror"}]}]}`)
			f.jury(true, 9, 1, 19, 29, "dm1juror")
			e := newSlowEngine(t, k.block, k.loaded)
			w := f.slowWorker(e, t.TempDir())
			o := sealedObservation(8, 9)
			o.reveal = object{"prompt": redoPrompt, "answer": redoPrimaryAnswer, "psalt": redoSalt}
			o.readable = true
			w.audits["job1"] = o.audit
			if _, _, err := w.sendSealedVote(o, sealbox.VoteValid, nil); err != nil || !strings.HasPrefix(f.read("seal-job1-redo-dm1juror"), "1 ") {
				t.Fatalf("setup: no redo seal (%v)\n%s", err, f.read("tx.log"))
			}
			duringTheCall(t, f, e, 20, 30, "revealed-job1-redo-dm1juror")
			w.judgeEach([]judgeObservation{o}, sealedJobs, w.judge)
			if got := f.read("revealed-job1-redo-dm1juror"); got != "valid" {
				t.Fatalf("the reveal phase passed behind the %s: revealed %q\n%s", k.name, got, f.read("tx.log"))
			}
			if !k.loaded && w.ledger.lastLoad == nil {
				t.Fatal("the model's load did not reach the ledger")
			}
		})
	}
}

// Outside a pass the duties have no job list: an engine call then moves nothing and forgets no record.
func TestSealedTickOutsideAPassForgetsNothing(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	w := f.worker(t.TempDir())
	w.sealed.every = time.Millisecond
	w.send(sealedObservation(10, 0), judgeTrue, false)
	before := f.read("tx.log")
	w.whileEngine(func() { time.Sleep(50 * time.Millisecond) })
	box, _ := w.sealedBox()
	if r, err := box.Load(w.seat("job1", sealbox.JuryAudit)); err != nil || r == nil || f.read("tx.log") != before {
		t.Fatalf("an engine call outside a pass moved or forgot a seat: %v\n%s", err, f.read("tx.log"))
	}
}

// A retried abstention whose late seal falls due while an engine call runs is sealed then, not after the call:
// one call may outlast the late seal's margin (sealedAbstainMargin, 30 blocks at the mainnet).
func TestSealedAbstentionIsSealedDuringASlowEngineCall(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
	w.audits["job1"] = o.audit
	w.sealed.every = 10 * time.Millisecond
	done := w.sealedPass(sealedJobs)
	w.whileEngine(func() {
		if err := os.WriteFile(filepath.Join(f.state, "height"), []byte("26"), 0600); err != nil {
			t.Error(err)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && f.read("seal-job1-audit-dm1juror") == ""; {
			time.Sleep(10 * time.Millisecond)
		}
		if err := os.WriteFile(filepath.Join(f.state, "height"), []byte("31"), 0600); err != nil {
			t.Error(err)
		}
	})
	done()
	if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("the abstention's late seal waited for the engine call\n%s", f.read("tx.log"))
	}
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "abstain" {
		t.Fatalf("revealed %q, want abstain", got)
	}
}

// A jury anchored while an engine call runs, with this judge on it, takes at once the verdict the judge sealed on
// the job's other jury (sealed judge review C1 and C3).
func TestSealedSeatAnchoredDuringASlowEngineCallTakesTheHeldVote(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 9)
	f.jury(true, 9, 1, 30, 40, "dm1juror", "dm1x")
	w := f.armedWorker(t.TempDir())
	w.sealed.every = 10 * time.Millisecond
	a := &judgeAudit{}
	w.audits["job1"] = a
	o := judgeObservation{judgeJob: sealedJobs[0], audit: a}
	w.watchSeats(o, time.Now())
	w.send(o, judgeFalse, false)
	if !strings.Contains(f.read("tx.log"), "seal job1 dm1juror redo 1 ") {
		t.Fatalf("setup: no redo seal\n%s", f.read("tx.log"))
	}
	done := w.sealedPass(sealedJobs)
	w.whileEngine(func() {
		for name, v := range map[string]string{"height": "11", "jury-0": `{"members":["dm1juror","dm1y"],"anchored_height":"10"}`,
			"block-10.json": `{"height":10,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"},{"key":"round","value":"1"},{"key":"commit_end","value":"30"},{"key":"reveal_end","value":"40"}]}]}`} {
			if err := os.WriteFile(filepath.Join(f.state, name), []byte(v), 0600); err != nil {
				t.Error(err)
			}
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline) && f.read("seal-job1-audit-dm1juror") == ""; {
			time.Sleep(10 * time.Millisecond)
		}
	})
	done()
	box, _ := w.sealedBox()
	r, err := box.Load(w.seat("job1", sealbox.JuryAudit))
	if err != nil || r == nil || r.Vote != sealbox.VoteInvalid || !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("the audit seat anchored during the call was not sealed with the held verdict: %+v %v\n%s", r, err, f.read("tx.log"))
	}
}

// A carried verdict is a valid or an invalid one: an abstention sealed on one jury is not carried to a new seat,
// which the judge judges again (sealHeldVote) and which holds a retried abstention meanwhile.
func TestSealedSeatDoesNotTakeAHeldAbstention(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 9)
	f.jury(true, 9, 1, 30, 40, "dm1juror", "dm1x")
	w := f.worker(t.TempDir())
	a := &judgeAudit{}
	o := judgeObservation{judgeJob: sealedJobs[0], audit: a}
	w.watchSeats(o, time.Now())
	if _, _, err := w.sendSealedVote(o, sealbox.VoteAbstain, nil); err != nil {
		t.Fatal(err)
	}
	f.set("height", 11)
	f.set("jury-0", `{"members":["dm1juror","dm1y"],"anchored_height":"10"}`)
	f.set("block-10.json", `{"height":10,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"},{"key":"round","value":"1"},{"key":"commit_end","value":"30"},{"key":"reveal_end","value":"40"}]}]}`)
	w.watchSeats(o, time.Now())
	if strings.Contains(f.read("tx.log"), "seal job1 dm1juror audit") || !a.onAudit || a.auditAt != 10 || a.done {
		t.Fatalf("an abstention was carried to the new seat, or the seat not placed: %+v\n%s", a, f.read("tx.log"))
	}
	// The bare seat holds a retried abstention (consensus review R4): `ABSTAIN`, sealed only late in its commit phase.
	if !a.abstainPending || a.abstainFinal || a.abstainVote != sealbox.VoteAbstain {
		t.Fatalf("the bare seat holds abstention pending=%v final=%v vote=%d, want a retried abstention", a.abstainPending, a.abstainFinal, a.abstainVote)
	}
}

// A pass reads the relay once for each job it observes (relayGet: up to 10 s, then 0.3 s), before any judgement: with
// a relay that hangs and 31 disputed jobs those reads outlast the mainnet's reveal phase (60 blocks, 300 s). Here each
// read takes one block, and job1's whole reveal phase (21 to 30) passes during the reads: the sealed duties run
// between them (consensus review R5).
func TestSealedRevealIsNotMissedBehindSlowRelayReads(t *testing.T) {
	f := newSealedFake(t)
	f.set("height", 12)
	f.jury(false, 10, 1, 20, 30, "dm1juror")
	rows := []string{`{"job_id":"job1","miner_id":"dm1primary","state":"open+paid+optimistic+disputed"}`}
	var events []string
	for n := 2; n <= 31; n++ {
		job := fmt.Sprintf("job%d", n)
		rows = append(rows, fmt.Sprintf(`{"job_id":%q,"miner_id":"dm1primary","state":"open+paid+optimistic+disputed"}`, job))
		events = append(events, fmt.Sprintf(`{"type":"audit_requested","attributes":[{"key":"job_id","value":%q},{"key":"committee","value":"dm1juror"}]}`, job))
		f.set("jury-"+job+"-0", `{"members":["dm1juror"],"anchored_height":"9"}`)
	}
	f.set("list-job", `{"job":[`+strings.Join(rows, ",")+`],"pagination":{}}`)
	f.set("block-9.json", `{"height":9,"txs_results":null,"finalize_block_events":[`+strings.Join(events, ",")+`]}`)
	var mu sync.Mutex
	relay := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		h, _ := os.ReadFile(filepath.Join(f.state, "height"))
		var n int
		_, _ = fmt.Sscan(strings.TrimSpace(string(h)), &n)
		_ = os.WriteFile(filepath.Join(f.state, "height"), []byte(fmt.Sprint(n+1)), 0600)
		mu.Unlock()
		_, _ = rw.Write([]byte(`{}`))
	}))
	t.Cleanup(relay.Close)
	w := f.worker(t.TempDir())
	w.relay = relay.URL
	w.options.pause = time.Hour
	w.sealed.every = time.Millisecond
	w.send(sealedObservation(10, 0), judgeTrue, false)
	if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("setup: no seal\n%s", f.read("tx.log"))
	}
	f.set("height", 15)
	if err := w.pass(); err != nil {
		t.Fatal(err)
	}
	if h := f.read("height"); h != "46" {
		t.Fatalf("setup: the chain is at %s after the pass's 31 relay reads, 46 expected", h)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
		t.Fatalf("job1's reveal phase passed behind the relay reads: revealed %q\n%s", got, f.read("tx.log"))
	}
}

// A pass that ends early still moves the seats this judge holds: a reveal phase waits neither for the dispute list
// nor for the reveal markers. With the list unreadable, no record is forgotten.
func TestSealedDutiesRunWhenAPassEndsEarly(t *testing.T) {
	for _, k := range []string{"list unreadable", "markers unreadable"} {
		t.Run(k, func(t *testing.T) {
			f := reviewFake(t)
			dir := t.TempDir()
			f.set("height", 10)
			f.jury(false, 10, 1, 20, 30, "dm1juror")
			w := f.worker(dir)
			w.relay = "http://127.0.0.1:1"
			w.options.epoch = 600
			w.send(sealedObservation(10, 0), judgeTrue, false)
			if k == "list unreadable" {
				f.set("list-unreadable", 1)
			} else {
				w.relay = absentRevealRelay(t)
				t.Setenv("DENDRA_JUDGE_TWOSTAGE_NOREVEAL", "1")
				f.set("commit-e0__reveals__dm1primary", "not json")
			}
			f.set("height", 21)
			if err := w.pass(); err == nil {
				t.Fatal("setup: the pass did not end early")
			}
			if got := f.read("revealed-job1-audit-dm1juror"); got != "valid" {
				t.Fatalf("revealed %q behind an early return\n%s", got, f.read("tx.log"))
			}
			box, _ := w.sealedBox()
			if r, err := box.Load(w.seat("job1", sealbox.JuryAudit)); err != nil || r == nil {
				t.Fatalf("a record was forgotten on an early return: %v", err)
			}
		})
	}
}
