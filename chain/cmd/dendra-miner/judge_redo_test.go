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
	"testing"
)

// A redo jury in the open on a chain from before G154 (jobs below 5; since G154 it votes, judge_redo.go::
// postRedoVerdict): each juror re-executes the disputed job and
// anchors the vector of its own answer under `<job>__redo__<juror>`; AdjudicateDispute compares the primary's
// vector with the fresh stake majority (cosineGE at semanticThresholdBps). A juror computes the vector as the
// primary did (crypto.go::miner.handle: Generate at the request's max_out, then Embedding), and only on a prompt
// that opens the primary's anchored commitment: the relay is not trusted, and a forged prompt would make an
// honest juror disagree with an honest primary.

const (
	redoPrompt        = "What is the capital of France?"
	redoPrimaryAnswer = "Paris is the capital of France."
	// Other words than the primary's: the lexical embedding (engine.FeatureEmbed) reads words, not their order, so
	// the two vectors differ and the bench can tell whose vector is anchored.
	redoJurorAnswer = "Paris, on the Seine."
	redoSalt        = "primary-salt"
)

type redoEngine struct {
	mu      sync.Mutex
	prompts []string
	limits  []int
	srv     *httptest.Server
	noReq   bool
}

func newRedoEngine(t *testing.T) *redoEngine {
	e := &redoEngine{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/generate":
			var body struct {
				Prompt  string `json:"prompt"`
				Options struct {
					NumPredict int `json:"num_predict"`
				} `json:"options"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			e.mu.Lock()
			e.prompts = append(e.prompts, body.Prompt)
			e.limits = append(e.limits, body.Options.NumPredict)
			e.mu.Unlock()
			_, _ = fmt.Fprintf(w, `{"response": %q, "prompt_eval_count": 3, "eval_count": 5, "done": true}`, redoJurorAnswer)
		case r.URL.Path == "/req/job1__dm1primary" && !e.noReq:
			_, _ = w.Write([]byte(`{"max_out": 90}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *redoEngine) calls() ([]string, []int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.prompts...), append([]int(nil), e.limits...)
}

// redoWorld: a redo jury anchored in the open at height 9 (`redo_committee_anchored` without a clock), the juror
// seated on it alone, the primary's commit anchored with its question commitment bound to its answer and the work
// model it declared, which is the juror's.
func redoWorld(t *testing.T) (*sealedFake, *redoEngine) {
	f := newSealedFake(t)
	f.set("height", 12)
	f.set("jury-1", `{"members":["dm1juror","dm1other"],"anchored_height":"9"}`)
	f.set("block-9.json", `{"height":9,"txs_results":[{"code":0,"events":[{"type":"redo_committee_anchored","attributes":[
{"key":"job_id","value":"job1"},{"key":"seats","value":"2"},{"key":"committee","value":"dm1juror,dm1other"}]}]}]}`)
	pc := digest([]byte(redoSalt+"|"+redoPrompt)) + ":" + answerCommitment(redoSalt, redoPrimaryAnswer)
	f.set("commit-job1__dm1primary", fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q,"model_id":"text-a"}}`, pc, featureEmbed(redoPrimaryAnswer)))
	t.Setenv("DENDRA_MODEL_ID", "text-a") // the juror's work model, the primary's
	// The adjudication is a paid message (chaincli.TxRetry): outside the running testnet it needs a gas price.
	t.Setenv("DENDRA_MIN_GAS_PRICES", "0.025udndr")
	return f, newRedoEngine(t)
}

func (f *sealedFake) redoWorker(e *redoEngine, dir string) *judgeWorker {
	w := f.worker(dir)
	w.relay = e.srv.URL
	w.engine.reference = engine{Name: "ollama", Endpoint: e.srv.URL, Model: "work-model", EmbedMode: "hash"}
	return w
}

func redoObservation(prompt string) judgeObservation {
	o := sealedObservation(0, 9)
	o.audit.onAudit = false
	o.reveal = object{"prompt": prompt, "answer": redoPrimaryAnswer, "psalt": redoSalt}
	o.readable = true
	return o
}

// The juror re-executes the job once, on the work engine, with the revealed prompt and the request's output cap,
// and anchors the vector of its own answer under its redo key, kind redo, with the work model's flags. Nothing is
// judged for a seat on the redo jury alone. A restarted juror finds its commit and sends nothing again.
func TestOpenRedoJurorReexecutesAndAnchorsItsVector(t *testing.T) {
	f, e := redoWorld(t)
	t.Setenv("DENDRA_MODEL_ID", "text-a")
	dir := t.TempDir()
	w := f.redoWorker(e, dir)
	o := redoObservation(redoPrompt)
	w.judge(o)
	vec := featureEmbed(redoJurorAnswer)
	log := f.read("tx.log")
	if want := "create-commit job1__redo__dm1juror " + vec + " " + vec + " redo"; !strings.Contains(log, want) {
		t.Fatalf("no redo commit of the juror's own vector\nwant %s\n%s", want, log)
	}
	if strings.Contains(log, featureEmbed(redoPrimaryAnswer)) || strings.Contains(log, "__verdict__") {
		t.Fatalf("the juror anchored the primary's vector or a verdict\n%s", log)
	}
	if !strings.Contains(f.read("calls.log"), "--model-id text-a") {
		t.Fatalf("the redo commit does not name the work model\n%s", f.read("calls.log"))
	}
	prompts, limits := e.calls()
	if len(prompts) != 1 || prompts[0] != redoPrompt || limits[0] != 90 {
		t.Fatalf("engine calls %q at limits %v: one generation of the revealed prompt at max_out 90 expected", prompts, limits)
	}
	if !o.audit.done {
		t.Fatal("a seat on the redo jury alone stays open after its re-commit")
	}
	if o.audit.tries != 0 || o.audit.abstainPending || len(w.ledger.said) != 0 {
		t.Fatalf("a seat on the redo jury alone was judged as an audit seat: tries %d, abstention pending %v, %v",
			o.audit.tries, o.audit.abstainPending, w.ledger.said)
	}
	w2 := f.redoWorker(e, dir)
	o2 := redoObservation(redoPrompt)
	w2.judge(o2)
	if n := strings.Count(f.read("tx.log"), "create-commit job1__redo__dm1juror"); n != 1 {
		t.Fatalf("%d redo commits after a restart, one expected\n%s", n, f.read("tx.log"))
	}
	if prompts, _ := e.calls(); len(prompts) != 1 {
		t.Fatalf("the restarted juror generated again: %d calls", len(prompts))
	}
}

// A revealed prompt that does not open the primary's commitment is never re-executed (a forged reveal); neither
// is one whose commitment cannot be read, nor a job whose output cap cannot be read: nothing is anchored, and only
// the unreadable cases are tried again.
func TestOpenRedoJurorReexecutesOnlyAProvenPrompt(t *testing.T) {
	cases := []struct {
		name        string
		prompt      string
		setup       func(*sealedFake, *redoEngine)
		settledDone bool
	}{
		{"forged prompt", "What is the capital of Spain?", func(*sealedFake, *redoEngine) {}, true},
		{"commitment absent", redoPrompt, func(f *sealedFake, _ *redoEngine) {
			_ = os.Remove(filepath.Join(f.state, "commit-job1__dm1primary"))
		}, false},
		{"no question commitment", redoPrompt, func(f *sealedFake, _ *redoEngine) { f.set("commit-job1__dm1primary", `{"commit":{}}`) }, true},
		{"output cap unreadable", redoPrompt, func(_ *sealedFake, e *redoEngine) { e.noReq = true }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, e := redoWorld(t)
			c.setup(f, e)
			w := f.redoWorker(e, t.TempDir())
			o := redoObservation(c.prompt)
			w.judge(o)
			if strings.Contains(f.read("tx.log"), "__redo__") {
				t.Fatalf("anchored a redo commit\n%s", f.read("tx.log"))
			}
			if prompts, _ := e.calls(); len(prompts) != 0 {
				t.Fatalf("re-executed: %q", prompts)
			}
			if o.audit.done != c.settledDone {
				t.Fatalf("done=%v, want %v", o.audit.done, c.settledDone)
			}
		})
	}
}

// With --adjudicate, the juror asks for the adjudication once its vector is anchored, and asks again while the
// chain refuses (the dispute window not elapsed, the fresh committee below quorum): in the open nothing else
// concludes a redo jury before the dispute's deadline (audit_sampling.go::resolveDisputedAudit, branch (i)). The
// vector is not sent again, and the seat closes once the adjudication is included.
func TestOpenRedoJurorAdjudicatesUntilItConcludes(t *testing.T) {
	f, e := redoWorld(t)
	w := f.redoWorker(e, t.TempDir())
	w.options.adjudicate = true
	o := redoObservation(redoPrompt)
	w.judge(o)
	log := f.read("tx.log")
	if !strings.Contains(log, "adjudicate ") || strings.Index(log, "adjudicate ") < strings.Index(log, "create-commit job1__redo__") {
		t.Fatalf("no adjudication after the redo commit\n%s", log)
	}
	if o.audit.done {
		t.Fatal("a refused adjudication closed the seat")
	}
	f.set("adjudicate-ok", 1)
	o.audit.next = o.audit.first
	w.judge(o)
	log = f.read("tx.log")
	if n := strings.Count(log, "adjudicate "); n != 2 || strings.Count(log, "create-commit job1__redo__") != 1 || !o.audit.done {
		t.Fatalf("adjudications %d, done %v\n%s", n, o.audit.done, log)
	}
	w.judge(o)
	if n := strings.Count(f.read("tx.log"), "adjudicate "); n != 2 {
		t.Fatalf("adjudicated again after it concluded: %d", n)
	}
}

// A seat whose reveal does not open is never adjudicated by this juror: it anchored nothing.
func TestOpenRedoJurorWithNoVectorDoesNotAdjudicate(t *testing.T) {
	f, e := redoWorld(t)
	w := f.redoWorker(e, t.TempDir())
	w.options.adjudicate = true
	w.judge(redoObservation("What is the capital of Spain?"))
	if strings.Contains(f.read("tx.log"), "adjudicate ") {
		t.Fatalf("adjudicated without a vector\n%s", f.read("tx.log"))
	}
}

// A sealed redo jury takes no re-commit: its vote goes sealed (judge_sealed.go), and CreateCommit refuses a
// re-commit in the open on it.
func TestSealedRedoJuryTakesNoRecommit(t *testing.T) {
	f, e := redoWorld(t)
	f.set("block-9.json", `{"height":9,"txs_results":[{"code":0,"events":[{"type":"redo_committee_anchored","attributes":[
{"key":"job_id","value":"job1"},{"key":"commit_end","value":"30"},{"key":"reveal_end","value":"40"}]}]}]}`)
	f.clock(1, 30, 40)
	w := f.redoWorker(e, t.TempDir())
	open, settled, err := w.redoInTheOpen(redoObservation(redoPrompt))
	if err != nil || open || settled {
		t.Fatalf("a sealed redo jury read as open=%v settled=%v err=%v", open, settled, err)
	}
	if strings.Contains(f.read("tx.log"), "__redo__") {
		t.Fatalf("a re-commit went to a sealed redo jury\n%s", f.read("tx.log"))
	}
}

// The juror re-executes only a job whose primary declared the juror's own work model (and weights, when both read),
// and anchors only a vector of the primary's dimension: with the model registry off the redo draw takes jurors of
// any model, and a vector of another model or shape would read as a divergence and slash an honest primary
// (relecture argent s2, B1). Such a seat is settled with nothing anchored.
func TestOpenRedoJurorReexecutesOnlyThePrimarysModel(t *testing.T) {
	pc := digest([]byte(redoSalt+"|"+redoPrompt)) + ":" + answerCommitment(redoSalt, redoPrimaryAnswer)
	wide := strings.TrimSuffix(strings.Repeat("1,", 384), ",")
	cases := []struct {
		name, commit string
		generates    bool
	}{
		{"another model", fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q,"model_id":"text-x"}}`, pc, featureEmbed(redoPrimaryAnswer)), false},
		{"no model declared", fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q}}`, pc, featureEmbed(redoPrimaryAnswer)), false},
		{"other weights", fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q,"model_id":"text-a","weights_hash":"%s"}}`, pc, featureEmbed(redoPrimaryAnswer), strings.Repeat("ab", 32)), false},
		{"another dimension", fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q,"model_id":"text-a"}}`, pc, wide), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, e := redoWorld(t)
			f.set("commit-job1__dm1primary", c.commit)
			w := f.redoWorker(e, t.TempDir())
			o := redoObservation(redoPrompt)
			w.judge(o)
			if strings.Contains(f.read("tx.log"), "__redo__") {
				t.Fatalf("anchored a redo vector\n%s", f.read("tx.log"))
			}
			if prompts, _ := e.calls(); (len(prompts) > 0) != c.generates {
				t.Fatalf("generations %q", prompts)
			}
			if !o.audit.done || o.audit.redoVector {
				t.Fatalf("done=%v vector=%v: the seat settles with nothing anchored", o.audit.done, o.audit.redoVector)
			}
		})
	}
}

// A juror on a sealed audit jury and an open redo jury of the same job: while its re-execution waits (the request's
// cap unreadable), the audit seat is still judged, and its seal lands within the commit phase (relecture argent s2,
// C2); the redo seat stays open, tried again.
func TestAWaitingRedoDoesNotStarveTheAuditSeat(t *testing.T) {
	f, e := redoWorld(t)
	f.jury(false, 10, 1, 30, 40, "dm1juror", "dm1b")
	e.noReq = true
	w := f.redoWorker(e, t.TempDir())
	o := redoObservation(redoPrompt)
	o.audit.onAudit, o.audit.auditAt = true, 10
	w.audits["job1"] = o.audit
	for _, h := range []int{12, 20, 26, 28, 29} {
		f.set("height", h)
		o.audit.next = o.audit.first
		w.judgeEach([]judgeObservation{o}, sealedJobs, w.judge)
	}
	log := f.read("tx.log")
	if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("the audit seat was starved by the waiting redo\n%s", log)
	}
	if strings.Contains(log, "__redo__") || o.audit.done || o.audit.redoSettled {
		t.Fatalf("the redo seat closed without its vector: done=%v settled=%v\n%s", o.audit.done, o.audit.redoSettled, log)
	}
}

// The audit seat of that juror concludes (a final abstention, sealed at once) while its re-execution still waits:
// the job stays open, tried again, so that the redo seat is not dropped with it.
func TestAWaitingRedoKeepsTheJobOpenAfterTheAuditSeatConcludes(t *testing.T) {
	f, e := redoWorld(t)
	f.jury(false, 10, 1, 30, 40, "dm1juror", "dm1b")
	e.noReq = true
	w := f.redoWorker(e, t.TempDir())
	o := redoObservation(redoPrompt)
	o.audit.onAudit, o.audit.auditAt, o.audit.screened = true, 10, true
	w.audits["job1"] = o.audit
	w.judge(o)
	if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("the audit seat's final abstention was not sealed\n%s", f.read("tx.log"))
	}
	if o.audit.done || o.audit.tries == 0 || o.audit.redoSettled {
		t.Fatalf("the waiting redo seat was dropped: done=%v tries=%d settled=%v", o.audit.done, o.audit.tries, o.audit.redoSettled)
	}
}

// The adjudication pays a fee: outside the running testnet, with no gas price, it is refused before signing, and the
// judge's log names the cause instead of an unreadable broadcast.
func TestAnAdjudicationWithNoGasPriceSaysWhy(t *testing.T) {
	f, _ := redoWorld(t)
	t.Setenv("DENDRA_MIN_GAS_PRICES", "")
	w := f.worker(t.TempDir())
	state, detail := w.chain.judgeAdjudicate("job1")
	if state == "ok" || !strings.Contains(detail, "DENDRA_MIN_GAS_PRICES") {
		t.Fatalf("state %s detail %q: the missing gas price is not named", state, detail)
	}
	if strings.Contains(f.read("tx.log"), "adjudicate ") {
		t.Fatalf("a paid message without a price reached the CLI\n%s", f.read("tx.log"))
	}
}

// A juror on both open juries of a job whose audit verdict is already on the chain (posted before its redo seat was
// placed, or before a restart) and holds no vote in memory posts its redo verdict all the same: the vote of the audit
// verdict it reads on the chain, as a sealed redo jury seals the same vote as the audit. The audit verdict is not
// posted twice, and the job is done once the redo verdict is on the chain.
func TestOpenRedoJurorWithItsAuditVerdictOnChainPostsTheSameRedoVerdict(t *testing.T) {
	for _, v := range []string{"0", "1"} {
		t.Run("audit verdict "+v, func(t *testing.T) {
			f, e := redoWorld(t)
			f.set("commit-job1__dm1primary", fmt.Sprintf(`{"commit":{"prompt_commit":"pc","result_commit":%q,"model_id":"text-a"}}`, strings.Repeat("ab", 32)))
			f.set("commit-job1__verdict__dm1juror", fmt.Sprintf(`{"commit":{"prompt_commit":%q,"result_commit":%q,"kind":"verdict"}}`, v, v))
			w := f.redoWorker(e, t.TempDir())
			w.config.divergenceArmed = v == "0" // an invalid verdict is repeated only with the guard armed
			o := redoObservation(redoPrompt)
			o.audit.onAudit = true
			w.judge(o)
			log := f.read("tx.log")
			if !strings.Contains(log, "create-commit job1__redo__verdict__dm1juror "+v+" "+v+" verdict") {
				t.Fatalf("the redo verdict %s is not posted:\n%s", v, log)
			}
			if strings.Contains(log, "create-commit job1__verdict__dm1juror") {
				t.Fatalf("the audit verdict on the chain is posted again:\n%s", log)
			}
			if !o.audit.done {
				t.Fatal("the job is not done once both verdicts are on the chain")
			}
		})
	}
}
