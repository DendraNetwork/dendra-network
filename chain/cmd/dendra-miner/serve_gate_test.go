package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
)

// The config_hash of every create-commit the kit sends (G8): x/jobs/keeper/job_models.go::commitModelAllowed
// refuses, once the registry is enforced, a commit whose config_hash is not the digest of the registered compute
// configuration. Each emitter puts `--config-hash` after `--model-id` and `--weights-hash`, before `--kit-version`,
// and only when this process's dendrad lists the flag (presence.CommitConfigFlags, replaced here by
// configFlagsListed since the help it reads is read once per process).

const (
	gateConfig  = "41f8c3c0b1f3ccfee3923d1d4a21ca4c9022b2fb7ffe8469d5dc93ef60d2c902"
	gateWeights = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// configFlagsListed replaces commitConfigFlags for one test: listed says whether the dendrad lists the flag;
// asked records every hash it was given.
func configFlagsListed(t *testing.T, listed bool) *[]string {
	t.Helper()
	var asked []string
	saved := commitConfigFlags
	t.Cleanup(func() { commitConfigFlags = saved })
	commitConfigFlags = func(h string) []string {
		asked = append(asked, h)
		if !listed || h == "" {
			return nil
		}
		return []string{"--config-hash", h}
	}
	return &asked
}

// fixedGate answers one verdict for every model and records what it was asked.
type fixedGate struct {
	mu    sync.Mutex
	v     models.Verdict
	asked []string
}

func (g *fixedGate) Verdict(_ models.Chain, role models.Role, id, engineModel string) models.Verdict {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = append(g.asked, string(role)+":"+id+":"+engineModel)
	v := g.v
	v.Model, v.Role = id, role
	return v
}

func served(ctx uint32) models.Verdict {
	return models.Verdict{Serve: true, Armed: true, WeightsHash: gateWeights, ConfigHash: gateConfig, ContextTokens: ctx}
}

func refused(why string) models.Verdict {
	return models.Verdict{Armed: true, Refusals: []string{why}}
}

// The journal entry of an answer keeps the config_hash of the verdict in force when the job ran, so that a replay
// after a restart or an update sends what was computed then; an entry of an earlier kit has none and is replayed
// without one, never with a hash it did not record.
func TestJournalCarriesTheConfigHashOfTheRun(t *testing.T) {
	m := miner{dir: t.TempDir(), model: "text-a", whash: gateWeights}
	m.serving.verdict = served(8192)
	e := m.journalEntry("-1,2,3", "prompt-hash", m.commitWeights(), "")
	if e["config_hash"] != gateConfig || e["model_id"] != "text-a" || e["weights_hash"] != gateWeights {
		t.Fatalf("entry %v", e)
	}
	if err := m.writeJournal(object{"job1__dm1": e}); err != nil {
		t.Fatal(err)
	}
	restarted := miner{dir: m.dir, model: "text-b"}
	restarted.serving.verdict = models.Verdict{Serve: true, ConfigHash: strings.Repeat("f", 64)}
	got, err := restarted.journal()
	if err != nil {
		t.Fatal(err)
	}
	asked := configFlagsListed(t, true)
	want := []string{"--model-id", "text-a", "--weights-hash", gateWeights, "--config-hash", gateConfig}
	if f := journalFlags(obj(got["job1__dm1"])); !reflect.DeepEqual(f, want) {
		t.Fatalf("replayed flags %v, want %v", f, want)
	}
	if !reflect.DeepEqual(*asked, []string{gateConfig}) {
		t.Fatalf("asked %v", *asked)
	}
	old := object{"commit": "-1,2,3", "pcommit": "p", "model_id": "text-a", "weights_hash": gateWeights, "ts": 1}
	if f := journalFlags(old); !reflect.DeepEqual(f, want[:4]) {
		t.Fatalf("an entry of an earlier kit: %v", f)
	}
	configFlagsListed(t, false)
	if f := journalFlags(obj(got["job1__dm1"])); !reflect.DeepEqual(f, want[:4]) {
		t.Fatalf("a dendrad without the flag: %v", f)
	}
	none := miner{model: "text-a"}
	if e := none.journalEntry("c", "p", none.commitWeights(), ""); e["config_hash"] != nil {
		t.Fatalf("an entry without a verdict carries %v", e["config_hash"])
	}
}

// The daemon's create-commit, first send and replay alike, carries the entry's config_hash in its place.
func TestAnswerCommitCarriesTheConfigHash(t *testing.T) {
	for _, listed := range []bool{true, false} {
		f := newSealedFake(t)
		f.set("height", 12)
		configFlagsListed(t, listed)
		m := &miner{id: "dm1miner", chain: chain{chaincli.Chain{ID: "dm1miner", ChainID: "dendra-bench", Backend: "test"}}}
		e := object{"commit": "c1", "pcommit": "p1", "model_id": "text-a", "weights_hash": gateWeights, "config_hash": gateConfig}
		m.anchor("job1__dm1miner", e, 1)
		calls := f.read("calls.log")
		want := "tx jobs create-commit --model-id text-a --weights-hash " + gateWeights + " --config-hash " + gateConfig + " --from dm1miner"
		if !listed {
			want = "tx jobs create-commit --model-id text-a --weights-hash " + gateWeights + " --from dm1miner"
		}
		if !strings.Contains(calls, want) || strings.Contains(calls, "--config-hash") != listed {
			t.Fatalf("listed %v: want %q\n%s", listed, want, calls)
		}
	}
}

// The daemon takes no job on a model the gate refuses, says why once, and imposes the registry's context on the
// engine of a model it serves.
func TestDaemonServesOnlyWhatTheGateServes(t *testing.T) {
	g := &fixedGate{v: refused("its weights file is 3 bytes, the registry lists 4 bytes")}
	m := &miner{model: "text-a", engine: engine{Name: "ollama", Model: "text-a:latest"}}
	m.serving.gate = g
	// Asked twice: each pass asks the gate again.
	if first, second := m.serves(), m.serves(); first || second {
		t.Fatal("a refused model is served")
	}
	if !reflect.DeepEqual(g.asked, []string{"work:text-a:text-a:latest", "work:text-a:text-a:latest"}) {
		t.Fatalf("asked %v", g.asked)
	}
	if !strings.Contains(m.serving.said, "3 bytes") {
		t.Fatalf("said %q", m.serving.said)
	}
	g.v = served(8192)
	if !m.serves() || m.engine.NumCtx != 8192 {
		t.Fatalf("served %v, num_ctx %d", m.serving.verdict, m.engine.NumCtx)
	}
	// The entry names the weights the gate checked, not the hash the daemon read at its start.
	m.whash = strings.Repeat("9", 64)
	if e := m.journalEntry("c", "p", m.commitWeights(), ""); e["config_hash"] != gateConfig || e["weights_hash"] != gateWeights {
		t.Fatalf("entry %v", e)
	}
	// No gate (a backend without weights) and no model named serve as before.
	if free := (&miner{}); !free.serves() {
		t.Fatal("no gate refused")
	}
	unnamed := &miner{}
	unnamed.serving.gate = g
	if !unnamed.serves() || len(g.asked) != 3 {
		t.Fatalf("no model named asked the gate: %v", g.asked)
	}
}

// The daemon's pass does not even fetch a listed request while the gate refuses its model, and fetches it once
// the gate serves the model.
func TestPassTakesNoJobOnARefusedModel(t *testing.T) {
	key := fmt.Sprintf("job%d__dm1miner", time.Now().UnixMilli())
	var mu sync.Mutex
	var fetched []string
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			fmt.Fprint(w, `{"models":[{"name":"text-a:latest"}]}`)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/list") {
			_, _ = w.Write([]byte(`{"req":["` + key + `"],"res":[]}`))
			return
		}
		mu.Lock()
		fetched = append(fetched, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	defer relay.Close()
	g := &fixedGate{v: refused("its weights file is 3 bytes, the registry lists 4 bytes")}
	m := &miner{id: "dm1miner", relay: relay.URL, dir: t.TempDir(), model: "text-a", epochAt: time.Now(),
		engine: engine{Name: "ollama", Endpoint: relay.URL, Model: "text-a:latest"}, done: map[string]bool{}}
	m.serving.gate = g
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(fetched) != 0 || len(g.asked) != 1 {
		t.Fatalf("refused model: fetched %v, gate asked %v", fetched, g.asked)
	}
	mu.Unlock()
	failures := m.failures()
	obj(failures[key])["next_at"] = 0
	m.writeFailures(failures)
	g.v = served(8192)
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(fetched, []string{"/req/" + key}) {
		t.Fatalf("served model: fetched %v", fetched)
	}
}

// A verdict in the open names the judge, its weights and the judge's config_hash, in that order.
func TestVerdictCommitCarriesTheJudgeConfigHash(t *testing.T) {
	for _, listed := range []bool{true, false} {
		f := newSealedFake(t)
		f.set("height", 12)
		configFlagsListed(t, listed)
		w := f.worker(t.TempDir())
		// The weights named are those the gate checked, not the hash the worker read at its start.
		w.model, w.weights = "judge-1", strings.Repeat("9", 64)
		w.serving.judge.gate = &fixedGate{v: served(4096)}
		w.serving.judge.verdict = served(4096)
		w.postVerdict("job1", judgeTrue)
		calls := f.read("calls.log")
		want := "tx jobs create-commit --model-id judge-1 --weights-hash " + gateWeights + " --config-hash " + gateConfig + " --from dm1juror"
		if !listed {
			want = "tx jobs create-commit --model-id judge-1 --weights-hash " + gateWeights + " --from dm1juror"
		}
		if !strings.Contains(calls, want) || strings.Contains(calls, "--config-hash") != listed {
			t.Fatalf("listed %v: want %q\n%s", listed, want, calls)
		}
	}
}

// A judge whose model the gate refuses judges nothing and sends no verdict, but the votes it already sealed are still
// revealed: seal-verdict and reveal-verdict name no model.
func TestJudgePassStopsOnARefusedJudge(t *testing.T) {
	f := newSealedFake(t)
	dir := t.TempDir()
	f.set("height", 10)
	f.jury(false, 10, 1, 20, 30, "dm1a", "dm1juror", "dm1b")
	f.armedWorker(dir).send(sealedObservation(10, 0), judgeFalse, false)
	f.set("list-job", `{"job":[{"job_id":"job1","miner_id":"dm1primary","state":"disputed"}]}`)
	f.set("height", 21) // the reveal is simulated at 21, past the commit phase that ends at 20 (sealedChain)
	w := f.armedWorker(dir)
	w.model = "judge-1"
	g := &fixedGate{v: refused("kv_cache_type: the engine runs f16, the registry asks q8_0")}
	w.serving.judge.gate, w.serving.work.gate = g, &fixedGate{v: served(0)}
	if err := w.pass(); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "invalid" {
		t.Fatalf("a refused judge left its sealed vote unrevealed: %q\n%s", got, f.read("tx.log"))
	}
	a := w.audits["job1"]
	if a == nil || a.done || a.vote != judgeUnknown || a.abstainPending || strings.Contains(f.read("tx.log"), "create-commit") {
		t.Fatalf("a refused judge judged, or lost sight of the vote its seat holds: audit %+v\n%s", a, f.read("tx.log"))
	}
	if !strings.Contains(w.serving.judge.said, "q8_0") || len(g.asked) != 1 || g.asked[0] != "judge:judge-1:judge-1" {
		t.Fatalf("said %q, asked %v", w.serving.judge.said, g.asked)
	}
	g.v = served(4096)
	_ = w.pass()
	if w.engine.numCtx != 4096 {
		t.Fatalf("num_ctx %d", w.engine.numCtx)
	}
}

// A judge whose model the gate refuses still seals, by its deadline, the abstention it was retrying on a sealed jury
// (judge_sealed.go::sealedAbstentions), and reveals it: the seal names no model, and the seat is never counted mute.
func TestARefusedJudgeStillSealsItsPendingAbstention(t *testing.T) {
	f, w, o := abstainWorld(t)
	w.abstain(o, "gen-fail", judgeReason("gen-fail"), true)
	w.audits["job1"] = o.audit
	f.set("list-job", `{"job":[{"job_id":"job1","miner_id":"dm1primary","state":"disputed"}]}`)
	w.model = "judge-1"
	w.serving.judge.gate = &fixedGate{v: refused("kv_cache_type: the engine runs f16, the registry asks q8_0")}
	w.serving.work.gate = &fixedGate{v: served(0)}
	f.set("height", 27) // margin max(3, 20/4) = 5: due from 25, the commit phase ends at 30
	if err := w.pass(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(f.read("seal-job1-audit-dm1juror"), "1 ") {
		t.Fatalf("a refused judge left its pending abstention unsealed\n%s", f.read("tx.log"))
	}
	if strings.Contains(f.read("tx.log"), "create-commit") {
		t.Fatalf("a refused judge took new work\n%s", f.read("tx.log"))
	}
	f.set("height", 31)
	if err := w.pass(); err != nil {
		t.Fatal(err)
	}
	if got := f.read("revealed-job1-audit-dm1juror"); got != "abstain" {
		t.Fatalf("revealed %q, want abstain\n%s", got, f.read("tx.log"))
	}
}

// The redo re-inference names the work model and its config_hash: a redo is a commit on the job's model
// (x/jobs/keeper/job_models.go::commitModelAllowed, CommitKeyRedo), not on the judge.
func TestRedoCommitCarriesTheWorkConfigHash(t *testing.T) {
	for _, listed := range []bool{true, false} {
		f, e := redoWorld(t)
		configFlagsListed(t, listed)
		w := f.redoWorker(e, t.TempDir())
		g := &fixedGate{v: served(2048)}
		w.serving.work.gate = g
		w.judge(redoObservation(redoPrompt))
		calls := f.read("calls.log")
		want := "tx jobs create-commit --model-id text-a --weights-hash " + gateWeights + " --config-hash " + gateConfig + " --from dm1juror"
		if !listed {
			want = "tx jobs create-commit --model-id text-a --weights-hash " + gateWeights + " --from dm1juror"
		}
		if !strings.Contains(calls, want) || strings.Contains(calls, "--config-hash") != listed {
			t.Fatalf("listed %v: want %q\n%s", listed, want, calls)
		}
		if len(g.asked) == 0 || g.asked[0] != "work:text-a:work-model" || w.engine.reference.NumCtx != 2048 {
			t.Fatalf("asked %v, num_ctx %d", g.asked, w.engine.reference.NumCtx)
		}
	}
}

// A redo seat waits while the gate refuses the work model: nothing is generated, nothing is committed.
func TestRedoWaitsForAServableWorkModel(t *testing.T) {
	f, e := redoWorld(t)
	configFlagsListed(t, true)
	w := f.redoWorker(e, t.TempDir())
	w.serving.work.gate = &fixedGate{v: refused("the engine serves weights x, which are not among the files the registry lists for it")}
	o := redoObservation(redoPrompt)
	w.judge(o)
	if prompts, _ := e.calls(); len(prompts) != 0 || strings.Contains(f.read("tx.log"), "__redo__") || o.audit.redoSettled {
		t.Fatalf("generated %v, tx %s, settled %v", prompts, f.read("tx.log"), o.audit.redoSettled)
	}
}

// The judge's calls carry the context of the judge's record, its reference generations the work model's.
func TestJudgeCallsImposeTheContext(t *testing.T) {
	var mu sync.Mutex
	opts := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			_, _ = io.WriteString(w, `{"models":[{"name":"judge-1:latest","context_length":4096},{"name":"work-model:latest","context_length":2048}]}`)
			return
		case "/api/embed":
			chatModelCannotEmbed(w)
			return
		case "/api/chat", "/api/generate":
			var d struct {
				Options map[string]any `json:"options"`
			}
			_ = json.NewDecoder(r.Body).Decode(&d)
			mu.Lock()
			opts[r.URL.Path] = d.Options
			mu.Unlock()
			_, _ = io.WriteString(w, `{"message":{"content":"YES"},"response":"ok","prompt_eval_count":1,"eval_count":1}`)
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()
	e := judgeEngine{endpoint: srv.URL, model: "judge-1", timeout: judgeDuration(5), numCtx: 4096,
		reference: engine{Name: "ollama", Endpoint: srv.URL, Model: "work-model", EmbedMode: "hash", NumCtx: 2048}}
	if _, err := e.chat(judgeCoherenceRules, judgeField{"TEXT", "Paris is the capital of France."}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.generate("What is the capital of France?", nil, 0); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if n, _ := opts["/api/chat"]["num_ctx"].(float64); n != 4096 {
		t.Fatalf("chat options %v", opts["/api/chat"])
	}
	if n, _ := opts["/api/generate"]["num_ctx"].(float64); n != 2048 {
		t.Fatalf("generate options %v", opts["/api/generate"])
	}
}

func TestChangedCardFinishesJournal(t *testing.T) {
	if os.Getenv("DENDRA_JOURNAL_FIXTURE") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestChangedCardFinishesJournal$")
		cmd.Env = append(os.Environ(), "DENDRA_JOURNAL_FIXTURE=1", "DENDRA_CHAIN_ID=dendra")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	f := newSealedFake(t)
	f.set("height", 12)
	configFlagsListed(t, true)
	m := &miner{id: "dm1miner", model: "text-8gb", chain: chain{chaincli.Chain{ID: "dm1miner", ChainID: "dendra", Backend: "test"}}}
	e := object{"commit": gateWeights, "model_id": "text-24gb", "weights_hash": gateWeights, "config_hash": gateConfig}
	m.anchor("job1__dm1miner", e, 1)
	if calls := f.read("calls.log"); !strings.Contains(calls, "create-commit --model-id text-24gb --weights-hash "+gateWeights) {
		t.Fatal(calls)
	}
}
