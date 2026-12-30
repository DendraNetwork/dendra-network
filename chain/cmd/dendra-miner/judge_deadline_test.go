package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/sealbox"
)

// The deadlines of a sealed seat. Whatever keeps the judge from judging (its serve gate, its engine, a long judgement
// of another job or of this one), a seat it holds is found and answered before its commit phase ends.

type refusingGate struct{ serve bool }

func (g refusingGate) Verdict(_ models.Chain, role models.Role, id, _ string) models.Verdict {
	v := models.Verdict{Role: role, Model: id, Serve: g.serve}
	if !g.serve {
		v.Refusals = []string{"bench: the judge model is not served now"}
	}
	return v
}

// deadlineEngine is an engine whose chat calls wait until the bench releases them or the judge hangs up, and a relay
// that serves the reveal and the request of job1.
type deadlineEngine struct {
	url      string
	entered  chan struct{}
	released chan struct{}
	mu       sync.Mutex
	calls    int
	inFlight int
	most     int
	hungUp   int
	once     sync.Once
}

func newDeadlineEngine(t *testing.T, reveal object) *deadlineEngine {
	t.Helper()
	e := &deadlineEngine{entered: make(chan struct{}, 64), released: make(chan struct{})}
	count := func(f func()) { e.mu.Lock(); defer e.mu.Unlock(); f() }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasPrefix(r.URL.Path, "/api/") {
			count(func() { e.calls++ })
		}
		switch r.URL.Path {
		case "/reveal/job1__dm1juror__dm1primary":
			_ = json.NewEncoder(w).Encode(reveal)
		case "/req/job1__dm1primary":
			_, _ = w.Write([]byte(`{"max_out": 90}`))
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[{"name":"judge-model:latest","context_length":4096},{"name":"work-model:latest","context_length":4096}]}`))
		case "/api/generate":
			_, _ = fmt.Fprintf(w, `{"response": %q, "prompt_eval_count": 3, "eval_count": 5, "done": true}`, redoJurorAnswer)
		case "/api/chat":
			count(func() { e.inFlight++; e.most = max(e.most, e.inFlight) })
			defer count(func() { e.inFlight-- })
			e.entered <- struct{}{}
			select {
			case <-e.released:
			case <-r.Context().Done():
				count(func() { e.hungUp++ })
				return
			}
			_, _ = w.Write([]byte(`{"message":{"content":"YES"},"prompt_eval_count":7}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		}
	}))
	e.url = srv.URL
	t.Cleanup(func() { e.release(); srv.Close() })
	return e
}

func (e *deadlineEngine) release() { e.once.Do(func() { close(e.released) }) }

func (e *deadlineEngine) numbers() (calls, most, hungUp int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls, e.most, e.hungUp
}

var deadlineKey = []byte(strings.Repeat("k", 32))

// deadlineReveal is the reveal of job1 as the primary seals it for this judge.
func deadlineReveal(t *testing.T) object {
	plain, _ := json.Marshal(object{"prompt": redoPrompt, "answer": redoPrimaryAnswer, "psalt": redoSalt})
	return sealedJudgeInput(t, plain, 12)
}

func sealedJudgeInput(t *testing.T, plain []byte, size int) object {
	t.Helper()
	mine, err := ecdh.X25519().NewPrivateKey(deadlineKey)
	if err != nil {
		t.Fatal(err)
	}
	client := []byte(strings.Repeat("c", 32))
	theirs, _ := ecdh.X25519().NewPrivateKey(client)
	key, err := sessionKey(client, mine.PublicKey().Bytes(), "dendra/reveal/v1")
	if err != nil {
		t.Fatal(err)
	}
	block, _ := aes.NewCipher(key)
	gcm, err := cipher.NewGCMWithNonceSize(block, size)
	if err != nil {
		t.Fatal(err)
	}
	nonce := []byte(strings.Repeat("n", gcm.NonceSize()))
	return object{"client_eph_pk": hex.EncodeToString(theirs.PublicKey().Bytes()), "nonce": hex.EncodeToString(nonce),
		"ct": hex.EncodeToString(gcm.Seal(nil, nonce, plain, nil))}
}

// deadlineWorld is job1 under dispute, its reveal on the relay and this judge on its audit jury, sealed or in the open.
func deadlineWorld(t *testing.T, sealed bool) (*sealedFake, *deadlineEngine, *judgeWorker) {
	t.Helper()
	f, _ := redoWorld(t)
	_ = os.Remove(filepath.Join(f.state, "jury-1"))
	t.Setenv("DENDRA_STATUS_FILE", filepath.Join(t.TempDir(), "status.json"))
	f.set("list-job", reviewListJob)
	f.set("height", 11)
	f.jury(false, 10, 1, 20, 30, "dm1juror", "dm1x")
	if !sealed {
		f.set("block-10.json", `{"height":10,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job1"}]}]}`)
	}
	e := newDeadlineEngine(t, deadlineReveal(t))
	return f, e, f.deadlineWorker(e, t.TempDir())
}

func (f *sealedFake) deadlineWorker(e *deadlineEngine, dir string) *judgeWorker {
	w := counting(f.worker(dir))
	w.sk, w.relay, w.model = deadlineKey, e.url, "judge-model"
	w.config = defaultJudgeConfig()
	w.options.epoch, w.options.grace = 600, 1
	w.engine.endpoint, w.engine.model, w.engine.timeout = e.url, "judge-model", 30*time.Second
	w.engine.reference = engine{Name: "ollama", Endpoint: e.url, Model: "work-model", EmbedMode: "hash"}
	w.sealed.every = 10 * time.Millisecond
	return w
}

// put is set for a goroutine of the bench, which cannot stop the test.
func (f *sealedFake) put(name string, v any) {
	if err := os.WriteFile(filepath.Join(f.state, name), []byte(fmt.Sprint(v)), 0600); err != nil {
		f.t.Error(err)
	}
}

// waitFor waits a few seconds for a file of the fake chain.
func (f *sealedFake) waitFor(name string) string {
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if s := f.read(name); s != "" {
			return s
		}
	}
	return ""
}

// inTime runs one pass or judgement and stops the bench if it does not come back. The limit is for a pass that is stuck, not
// for a slow machine: a full battery beside other work took more than a minute on a pass that ends by itself.
func inTime(t *testing.T, e *deadlineEngine, what string, run func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); run() }()
	select {
	case <-done:
	case <-time.After(2 * time.Minute):
		e.release()
		<-done
		t.Fatalf("%s did not end by itself", what)
	}
}

const (
	sealOfJob1   = "seal-job1-audit-dm1juror"
	revealOfJob1 = "revealed-job1-audit-dm1juror"
)

// A judge drawn while its serve gate refuses (its engine is down, its weights are not read) seals an abstention in the
// last share of the commit phase, without an engine call, and reveals it, even if it restarted in between.
func TestASeatDrawnWhileTheGateRefusesIsAnswered(t *testing.T) {
	for _, tc := range []struct {
		name           string
		serve, restart bool
		stage          string
	}{{"refuses", false, false, "judge-not-served"}, {"refuses, restarts", false, true, "judge-not-served"}, {"serves", true, false, "no-reveal"}} {
		t.Run(tc.name, func(t *testing.T) {
			f, e, w := deadlineWorld(t, true)
			ready := func(w *judgeWorker) {
				w.serving.judge.gate = refusingGate{tc.serve}
				if tc.serve {
					w.relay = absentRevealRelay(t)
				}
			}
			ready(w)
			reviewPasses(t, f, w, 11, 13, 15, 16)
			if f.read(sealOfJob1) != "" {
				t.Fatalf("the seat was sealed while a verdict could still come\n%s", f.read("tx.log"))
			}
			reviewPasses(t, f, w, 17, 19)
			if !strings.HasPrefix(f.read(sealOfJob1), "1 ") {
				t.Fatalf("the commit phase ended without a seal\n%s", f.read("tx.log"))
			}
			if tc.restart {
				w.ledger.tally.keep()()
				w = f.deadlineWorker(e, w.dir)
				ready(w)
			}
			reviewPasses(t, f, w, 20, 21, 22)
			if got := f.read(revealOfJob1); got != "abstain" {
				t.Fatalf("revealed %q, want abstain\n%s", got, f.read("tx.log"))
			}
			if calls, _, _ := e.numbers(); calls != 0 {
				t.Fatalf("%d engine calls, none expected", calls)
			}
			resolve(w, "job1")
			wantStages(t, w, nil, nil, stages{tc.stage: 1}, nil)
		})
	}
}

// Once the gate serves again before the deadline, the seat is judged as if nothing had happened.
func TestASeatFoundWhileTheGateRefusesIsJudgedOnceItServes(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	e.release()
	w.serving.judge.gate = refusingGate{false}
	reviewPasses(t, f, w, 11, 12)
	w.serving.judge.gate = refusingGate{true}
	reviewPasses(t, f, w, 13, 21)
	if got := f.read(revealOfJob1); got != "valid" {
		t.Fatalf("revealed %q, want valid\n%s", got, f.read("tx.log"))
	}
	resolve(w, "job1")
	wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)
}

// A judge that starts while its engine is down opens all the same: it answers its seats, and judges once the engine
// answers.
func TestAJudgeStartsAndAnswersWhileItsEngineIsDown(t *testing.T) {
	for _, comesBack := range []bool{false, true} {
		t.Run(fmt.Sprintf("comes back %v", comesBack), func(t *testing.T) {
			f, e, w := deadlineWorld(t, true)
			e.release()
			down := httptest.NewServer(http.NotFoundHandler())
			down.Close()
			w.options.model = "judge-model"
			w.engine.shared = false
			w.engine.reference.Endpoint = down.URL
			if err := w.start(false); err != nil {
				t.Fatalf("the judge did not start: %v", err)
			}
			w.config = defaultJudgeConfig()
			told := 0
			for _, h := range []int{11, 12, 17, 19, 21} {
				f.set("height", h)
				if h == 12 && comesBack {
					w.engine.reference.Endpoint = e.url
					w.probeAt = time.Time{}
				}
				if err := w.pass(); err != nil {
					told++
				}
			}
			want, counted := "abstain", stages{"judge-not-served": 1}
			if comesBack {
				want = "valid"
			}
			if got := f.read(revealOfJob1); got != want {
				t.Fatalf("revealed %q, want %q\n%s", got, want, f.read("tx.log"))
			}
			if told != 1 {
				t.Fatalf("%d passes reported the engine, want 1: it is tried once a minute", told)
			}
			resolve(w, "job1")
			if comesBack {
				wantStages(t, w, stages{"sc-valid": 1}, nil, nil, nil)
			} else {
				wantStages(t, w, nil, nil, counted, nil)
			}
		})
	}
}

// A jury drawn on another job during a long judgement is found before the pass ends, sealed in the last share of its
// commit phase and revealed. The job list is read again at the pace of the seats, not at every turn, and nothing is
// judged beside the judgement under way.
func TestAJuryDrawnDuringALongJudgementIsAnswered(t *testing.T) {
	f, e, w := deadlineWorld(t, false)
	w.options.pause = 200 * time.Millisecond
	f.set("jury-job2-0", `{"members":["dm1a"],"anchored_height":"0"}`)
	started := time.Now()
	go func() {
		defer e.release()
		<-e.entered
		f.put("block-21.json", `{"height":21,"finalize_block_events":[{"type":"audit_requested","attributes":[{"key":"job_id","value":"job2"},{"key":"round","value":"1"},{"key":"commit_end","value":"40"},{"key":"reveal_end","value":"50"}]}]}`)
		f.put("jury-job2-0", `{"members":["dm1juror"],"anchored_height":"21"}`)
		f.put("commit_end", "40")
		f.put("reveal_end", "50")
		f.put("height", "22")
		f.put("list-job", strings.Replace(reviewListJob, `"job":[`, `"job":[{"job_id":"job2","miner_id":"dm1primary","state":"open+paid+optimistic+disputed"},`, 1))
		time.Sleep(time.Second)
		if f.read("seal-job2-audit-dm1juror") != "" {
			f.t.Error("the new seat was sealed while a verdict could still come")
		}
		f.put("height", "36")
		f.waitFor("seal-job2-audit-dm1juror")
		f.put("height", "41")
		f.waitFor("revealed-job2-audit-dm1juror")
	}()
	inTime(t, e, "the pass", func() {
		if err := w.pass(); err != nil {
			t.Error(err)
		}
	})
	if got := f.read("revealed-job2-audit-dm1juror"); got != "abstain" {
		t.Fatalf("job2: sealed %q, revealed %q during the judgement of job1, want abstain\n%s", f.read("seal-job2-audit-dm1juror"), got, f.read("tx.log"))
	}
	box, _ := w.sealedBox()
	if r, err := box.Load(w.seat("job2", sealbox.JuryAudit)); err != nil || r == nil {
		t.Fatalf("the pass ended on its first list and forgot the vote of job2: %v", err)
	}
	if !strings.Contains(f.read("tx.log"), "create-commit job1__verdict__dm1juror 1 1") {
		t.Fatalf("job1 lost its verdict\n%s", f.read("tx.log"))
	}
	lists, most := strings.Count(f.read("calls.log"), "query jobs list-job"), 2+int(time.Since(started)/w.options.pause)
	if lists < 2 || lists > most {
		t.Fatalf("the job list was read %d times, want 2 to %d", lists, most)
	}
	if _, most, _ := e.numbers(); most != 1 {
		t.Fatalf("%d judge calls ran together, want 1", most)
	}
	resolve(w, "job1", "job2")
	wantStages(t, w, stages{"sc-valid": 1}, nil, stages{"out-of-time": 1}, nil)
}

// A list that leaves out a job it named before (a node catching up) does not make the judge forget the abstention that
// waits on it.
func TestAShorterListDuringAJudgementForgetsNothing(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
	w.audits["job1"] = o.audit
	f.set("height", 26)
	f.set("list-job", `{"job":[],"pagination":{}}`)
	done := w.sealedPass(sealedJobs)
	relistNow(t, w)
	if len(w.sealed.jobs) != 1 {
		t.Fatalf("the pass goes on with %+v", w.sealed.jobs)
	}
	w.sealedTick()
	done()
	if !strings.HasPrefix(f.read(sealOfJob1), "1 ") {
		t.Fatalf("the abstention was forgotten\n%s", f.read("tx.log"))
	}
}

// relistNow reads the job list during a pass until a turn has taken the answer.
func relistNow(t *testing.T, w *judgeWorker) {
	t.Helper()
	w.listed = time.Time{}
	w.relist(time.Now())
	if w.sealed.read == nil {
		t.Fatal("the list was not asked for")
	}
	for deadline := time.Now().Add(10 * time.Second); w.sealed.read != nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the list did not come")
		}
		w.relist(time.Now())
	}
}

// Nor does a list that cannot be read, or whose reading breaks down.
func TestAnUnreadListDuringAJudgementForgetsNothing(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprintf("broken %v", broken), func(t *testing.T) {
			f, w, o := abstainWorld(t)
			w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
			w.audits["job1"] = o.audit
			f.set("height", 26)
			f.set("list-unreadable", "1")
			if broken {
				w.walks = &jobwalk.Shared{Fresh: time.Minute, Now: func() time.Time { panic("bench") }}
			}
			defer w.sealedPass(sealedJobs)()
			relistNow(t, w)
			w.sealedTick()
			if !strings.HasPrefix(f.read(sealOfJob1), "1 ") {
				t.Fatalf("the abstention was forgotten\n%s", f.read("tx.log"))
			}
		})
	}
}

// A new list brings the new state of a job. A reading that outlives its pass is older than the list of the next one, and
// is dropped.
func TestANewListReplacesTheStateOfAJob(t *testing.T) {
	f, w, _ := abstainWorld(t)
	f.set("list-job", `{"job":[{"job_id":"job1","miner_id":"dm1primary","state":"paid+disputed+resolved"}],"pagination":{}}`)
	done := w.sealedPass(sealedJobs)
	relistNow(t, w)
	if len(w.sealed.jobs) != 1 || !w.sealed.jobs[0].resolved {
		t.Fatalf("the pass goes on with %+v", w.sealed.jobs)
	}
	w.listed = time.Time{}
	w.relist(time.Now())
	done()
	defer w.sealedPass(sealedJobs)()
	for deadline := time.Now().Add(10 * time.Second); w.sealed.read != nil && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		w.relist(time.Now())
	}
	if w.sealed.read != nil || !w.sealed.jobs[0].disputed || !w.listed.IsZero() {
		t.Fatalf("the pass took the list of the one before: %+v", w.sealed.jobs)
	}
}

// A job found while a pass reads the relay is still answered during the judgement that follows, even if the list no longer
// reads by then.
func TestAJobFoundDuringTheRelayReadsIsKeptForTheJudgements(t *testing.T) {
	f, e, w := deadlineWorld(t, false)
	w.options.pause = 50 * time.Millisecond
	rows, events := "", []string{}
	for n := range 40 {
		job := fmt.Sprintf("other%d", n)
		rows += fmt.Sprintf(`{"job_id":%q,"miner_id":"dm1primary","state":"open+paid+optimistic+disputed"},`, job)
		events = append(events, fmt.Sprintf(`{"type":"audit_requested","attributes":[{"key":"job_id","value":%q}]}`, job))
		f.set("jury-"+job+"-0", `{"members":["dm1juror"],"anchored_height":"9"}`)
	}
	f.set("block-9.json", `{"height":9,"finalize_block_events":[`+strings.Join(events, ",")+`]}`)
	list := strings.Replace(reviewListJob, `"job":[`, `"job":[`+rows, 1)
	f.set("list-job", list)
	found := func() bool { return strings.Contains(f.read("calls.log"), "-- job2") }
	var once sync.Once
	next, _ := url.Parse(e.url)
	proxy := httputil.NewSingleHostReverseProxy(next)
	relay := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		once.Do(func() {
			f.drawJob2()
			f.put("list-job", strings.Replace(list, `"job":[`, `"job":[{"job_id":"job2","miner_id":"dm1primary","state":"open+paid+optimistic+disputed"},`, 1))
		})
		if !found() {
			time.Sleep(60 * time.Millisecond)
		}
		proxy.ServeHTTP(rw, r)
	}))
	defer relay.Close()
	w.relay = relay.URL
	go func() {
		defer e.release()
		<-e.entered
		if !found() {
			f.t.Error("setup: job2 was not found during the relay reads")
		}
		f.put("list-unreadable", "1")
		f.put("height", "36")
		f.waitFor("seal-job2-audit-dm1juror")
		f.put("height", "41")
	}()
	inTime(t, e, "the pass", func() { _ = w.pass() })
	if !strings.HasPrefix(f.read("seal-job2-audit-dm1juror"), "1 ") {
		t.Fatalf("job2 was forgotten\n%s", f.read("tx.log"))
	}
}

// The jobs found while the engine is tried stay in the pass, and an engine that answers has the weights of the judge's
// model read at once.
func TestTryingTheEngineKeepsTheJobsItFinds(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	w.options.pause = 50 * time.Millisecond
	slow := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline) && !strings.Contains(f.read("calls.log"), "-- job2"); {
			time.Sleep(10 * time.Millisecond)
		}
		_, _ = rw.Write([]byte(`{"response": "ok", "prompt_eval_count": 3, "eval_count": 5, "done": true}`))
	}))
	defer slow.Close()
	w.unproven, w.engine.shared, w.engine.reference.Endpoint = true, false, slow.URL
	before, err := w.listJobs()
	if err != nil {
		t.Fatal(err)
	}
	f.drawJob2()
	var jobs []judgeJob
	inTime(t, e, "the first call", func() { jobs, err = w.prove(before) })
	if err != nil || len(before) != 1 || len(jobs) != 2 {
		t.Fatalf("%d jobs before the call, %d after it, error %v; want 1, 2 and none", len(before), len(jobs), err)
	}
	if w.weightsAt.IsZero() {
		t.Fatal("the weights the verdicts name were not read")
	}
}

// A verdict reached as the time runs out stands.
func TestACutKeepsAReachedVerdict(t *testing.T) {
	over, cancel := context.WithCancel(context.Background())
	cancel()
	reached := judgeResult{Verdict: judgeTrue}
	if cutShort(over, reached, nil) || !cutShort(over, judgeResult{}, nil) || !cutShort(over, reached, errJudgeOutOfTime) || cutShort(context.Background(), judgeResult{}, nil) {
		t.Fatal("a judgement is cut short when its time is over and it holds no verdict")
	}
}

// A judgement that is still reading when its seat has to be sealed is cut: the abstention goes out in time, and the
// judge moves on with nothing left running on the engine.
func TestASlowJudgementEndsInASealedAbstention(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	go func() {
		<-e.entered
		f.put("height", "17")
	}()
	inTime(t, e, "the judgement", func() {
		if err := w.pass(); err != nil {
			t.Error(err)
		}
	})
	if h := f.read("height"); h != "17" || !strings.HasPrefix(f.read(sealOfJob1), "1 ") {
		t.Fatalf("height %s: no seal for the seat\n%s", h, f.read("tx.log"))
	}
	if !w.audits["job1"].done {
		t.Fatal("the judge would judge the job again")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, _, hungUp := e.numbers(); hungUp == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the cut judgement still runs on the engine")
		}
	}
	reviewPasses(t, f, w, 18, 21)
	if got := f.read(revealOfJob1); got != "abstain" {
		t.Fatalf("revealed %q, want abstain", got)
	}
	if w.engine.ctx != nil || w.sealed.ticked != nil {
		t.Fatal("the time bound of a judgement outlives it")
	}
	resolve(w, "job1")
	wantStages(t, w, nil, nil, stages{"out-of-time": 1}, nil)
}

// The same bound by the clock, for a chain that stops moving: the judgement ends when the commit phase would. The seat
// is sealed once the chain reaches the last share of the phase.
func TestAJudgementIsBoundedWhenTheChainStandsStill(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	w.sealed.block = 100 * time.Millisecond // nine blocks are left
	started := time.Now()
	inTime(t, e, "the judgement", func() {
		if err := w.pass(); err != nil {
			t.Error(err)
		}
	})
	if d := time.Since(started); d < 900*time.Millisecond || d > 6*time.Second {
		t.Fatalf("the judgement was cut after %s, want about 900ms", d)
	}
	if f.read(sealOfJob1) != "" {
		t.Fatalf("sealed before the last share\n%s", f.read("tx.log"))
	}
	reviewPasses(t, f, w, 17, 21)
	if got := f.read(revealOfJob1); got != "abstain" {
		t.Fatalf("revealed %q, want abstain\n%s", got, f.read("tx.log"))
	}
	resolve(w, "job1")
	wantStages(t, w, nil, nil, stages{"out-of-time": 1}, nil)
}

// A seat whose commit phase is over is not judged: nothing could be sealed, and no vote is written for it.
func TestASeatPastItsCommitPhaseIsNotJudged(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	f.set("height", 20) // the next block is past the last one of the phase
	inTime(t, e, "the pass", func() {
		if err := w.pass(); err != nil {
			t.Error(err)
		}
	})
	if calls, _, _ := e.numbers(); calls != 0 || f.read("tx.log") != "" {
		t.Fatalf("%d engine calls for a seat that is over\n%s", calls, f.read("tx.log"))
	}
	box, _ := w.sealedBox()
	if r, err := box.Load(w.seat("job1", sealbox.JuryAudit)); err != nil || r != nil {
		t.Fatalf("a vote was written for a seat that is over: %+v %v", r, err)
	}
	if !w.audits["job1"].done {
		t.Fatal("the judge would judge again a seat that is over")
	}
	resolve(w, "job1")
	wantStages(t, w, nil, nil, stages{"commit-over": 1}, nil)
}

// A cut judgement is not an attempt of its references: a judgement that starts again has all its retries.
func TestACutReadingDoesNotCountAgainstTheReferences(t *testing.T) {
	s := &judgeSplit{refs: []string{"a", "b"}}
	for range 5 {
		if _, err := s.failed(errJudgeOutOfTime, judgeConfig{genRetries: 2}, true); err != errJudgeOutOfTime || s.failures != 0 || s.stage != "" {
			t.Fatalf("err %v, %d failures, stage %q", err, s.failures, s.stage)
		}
	}
}

// A generation that was cut is not tried again.
func TestACutGenerationIsNotTriedAgain(t *testing.T) {
	yes := func(string) (judgeTruth, error) { return judgeTrue, nil }
	tries := 0
	f := judgeCalls{coherent: yes, relevant: func(string, string) (judgeTruth, error) { return judgeTrue, nil },
		generate: func(string, *int, float64) (string, error) { tries++; return "", errJudgeOutOfTime }}
	cfg := defaultJudgeConfig()
	cfg.genRetries, cfg.genDelay = 3, 0
	if _, err := judgeDecide("Paris.", redoPrompt, nil, cfg, f); err != errJudgeOutOfTime || tries != 1 {
		t.Fatalf("%d generations, error %v", tries, err)
	}
}

// The judge's model can take the time of a download to reach the engine. The seats drawn meanwhile are answered.
func TestSeatsAreAnsweredWhileTheModelIsFetched(t *testing.T) {
	f, e, w := deadlineWorld(t, true)
	heights := []int{12, 17, 19, 21, 22}
	w.waitForModel(e.url+"/no-engine", func() bool { return len(heights) > 0 }, func(time.Duration) {
		f.set("height", heights[0])
		heights = heights[1:]
	}, func(string) {})
	if got := f.read(revealOfJob1); got != "abstain" {
		t.Fatalf("revealed %q, want abstain\n%s", got, f.read("tx.log"))
	}
	if calls, _, _ := e.numbers(); calls != 0 {
		t.Fatalf("%d engine calls before the model is there, want none", calls)
	}
	run, err := os.ReadFile("run_verb.go")
	if err != nil || !strings.Contains(string(run), "w.waitForModel(s.JudgeEngine,") {
		t.Fatalf("the run verb waits for the model without answering the seats (%v)", err)
	}
}

// A clock is read once for each round, not at every turn: until its commit phase ends no other round can open.
func TestAWaitingSeatReadsItsClockOnce(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.audits["job1"] = o.audit
	if _, _, err := w.sendSealedVote(o, sealbox.VoteValid, nil); err != nil {
		t.Fatal(err)
	}
	seated := strings.Count(f.read("calls.log"), "audit-committee")
	for h := 13; h <= 29; h++ {
		f.set("height", h)
		if err := w.sealedDuties(sealedJobs); err != nil {
			t.Fatal(err)
		}
	}
	calls := f.read("calls.log")
	if n := strings.Count(calls, "block-results"); n != 1 {
		t.Errorf("%d reads of the jury clock during one commit phase, want 1", n)
	}
	if n := strings.Count(calls, "audit-committee") - seated; n != 0 {
		t.Errorf("%d reads of the jury for a sealed seat that only waits, want 0", n)
	}
	f.set("height", 31)
	if err := w.sealedDuties(sealedJobs); err != nil {
		t.Fatal(err)
	}
	if got := f.read(revealOfJob1); got != "valid" {
		t.Fatalf("revealed %q, want valid", got)
	}
}

// The same holds for a seat whose abstention waits for its late seal.
func TestAWaitingAbstentionReadsItsClockOnce(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
	w.audits["job1"] = o.audit
	for h := 13; h <= 24; h++ {
		f.set("height", h)
		w.sealedAbstentions(sealedJobs)
	}
	if n := strings.Count(f.read("calls.log"), "block-results"); n != 1 || f.read("tx.log") != "" {
		t.Fatalf("%d reads of the jury clock while the abstention waits, want 1\n%s", n, f.read("tx.log"))
	}
}
