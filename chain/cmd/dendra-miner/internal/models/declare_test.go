package models

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// fakeChain answers the four reads of a declaration and records the transactions it is asked to sign.
type fakeChain struct {
	current, models, params, miner string // JSON answers; "" fails the read
	after                          string // the miner record read after a transaction, "" keeps miner
	txOut                          string // the broadcast answer
	landed                         bool
	sent                           [][]string
}

func parse(s string) (wire.Object, error) {
	if s == "" {
		return nil, errors.New("node unreachable")
	}
	return wire.Parse([]byte(s))
}

func (f *fakeChain) Read(args ...string) (wire.Object, error) {
	switch strings.Join(args, " ") {
	case "query modelregistry current-models 0 --output json":
		return parse(f.current)
	case "query modelregistry models --output json":
		return parse(f.models)
	}
	return nil, fmt.Errorf("unexpected read %q", args)
}

func (f *fakeChain) Query(sub string, pos ...string) (wire.Object, error) {
	switch {
	case sub == "params" && len(pos) == 0:
		return parse(f.params)
	case sub == "get-miner" && len(pos) == 1 && pos[0] == "dm1miner":
		if len(f.sent) > 0 && f.after != "" {
			return parse(f.after)
		}
		return parse(f.miner)
	}
	return nil, fmt.Errorf("unexpected query %q %q", sub, pos)
}

func (f *fakeChain) Tx(sub string, pos, flags []string) (string, error) {
	f.sent = append(f.sent, append([]string{sub}, pos...))
	return f.txOut, nil
}

func (f *fakeChain) Fate(out string) (uint64, bool) { return 42, f.landed }

const (
	hash     = "A1B2C3D4E5F60718293A4B5C6D7E8F90A1B2C3D4E5F60718293A4B5C6D7E8F90"
	txOK     = `{"txhash":"` + hash + `","code":0}`
	txRefuse = `{"txhash":"` + hash + `","code":18,"raw_log":"model \"text-a\" is not registered"}`
	current  = `{"height":"100","work":[{"model":{"id":"text-a"}}],"judge":{"model":{"id":"judge-1"}},"embedder":{"model":{"id":"nomic-embed-text"}}}`
	registry = `{"models":[{"id":"text-a","activate_height":"10"},{"id":"text-b","activate_height":"10"},` +
		`{"id":"judge-1","kind":"MODEL_KIND_JUDGE","activate_height":"10"},{"id":"nomic-embed-text","activate_height":"10"},` +
		`{"id":"old","activate_height":"10","sunset_height":"101"},{"id":"gone","activate_height":"10","revoked_height":"50"},` +
		`{"id":"late","activate_height":"10","sunset_height":"110"},{"id":"later","activate_height":"10","sunset_height":"111"},` +
		`{"id":"soon","activate_height":"500"}]}`
	// judges announced ahead of the reading at 100: judge-2 is next, judge-3 after it, judge-x revoked first
	judges = `{"models":[{"id":"text-a","activate_height":"10"},{"id":"nomic-embed-text","activate_height":"10"},` +
		`{"id":"judge-1","kind":"MODEL_KIND_JUDGE","activate_height":"10"},{"id":"judge-3","kind":"MODEL_KIND_JUDGE","activate_height":"400"},` +
		`{"id":"judge-2","kind":3,"activate_height":"300"},{"id":"judge-x","kind":"MODEL_KIND_JUDGE","activate_height":"200","revoked_height":"90"},` +
		`{"id":"text-c","kind":"MODEL_KIND_TEXT","activate_height":"150"}]}`
	// judges activated before the reading at 100: judge-1 in force, judge-0 before it, judge-r revoked;
	// judge-1 reaches its sunset at 105, within SunsetMargin
	pastJudges = `{"models":[{"id":"text-a","activate_height":"10"},{"id":"nomic-embed-text","activate_height":"10"},` +
		`{"id":"judge-0","kind":"MODEL_KIND_JUDGE","activate_height":"5"},{"id":"judge-r","kind":"MODEL_KIND_JUDGE","activate_height":"7","revoked_height":"8"},` +
		`{"id":"judge-1","kind":"MODEL_KIND_JUDGE","activate_height":"10","sunset_height":"105"}]}`
	params8 = `{"params":{"enforce_model_registry":true,"max_served_models":"8"}}`
)

func miner(served ...string) string {
	var rows []string
	for i, id := range served {
		rows = append(rows, fmt.Sprintf(`{"model_id":%q,"since_height":"%d"}`, id, 20+i))
	}
	return `{"miner":{"miner_id":"dm1miner","operator":"dendra1op","served":[` + strings.Join(rows, ",") + `]}}`
}

func world() *fakeChain {
	return &fakeChain{current: current, models: registry, params: params8, miner: miner(), txOut: txOK, landed: true}
}

func reg(t *testing.T, f *fakeChain) Registry {
	t.Helper()
	r, err := ReadRegistry(f)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var kit = Wish{Work: []string{"text-a"}, Embedder: "nomic-embed-text"}

// The plan lists the work model and the kit's embedder, sorted as the chain stores them.
func TestPlanDeclaresTheWorkModelAndTheEmbedder(t *testing.T) {
	p := MakePlan(kit, reg(t, world()), 8)
	if want := []string{"nomic-embed-text", "text-a"}; !reflect.DeepEqual(p.Declare, want) || len(p.Skipped) != 0 {
		t.Fatalf("plan %+v, want %v and nothing skipped", p, want)
	}
}

// The judge in force is declared only when the judge role is on.
func TestPlanDeclaresTheJudgeOnlyWhenTheRoleIsOn(t *testing.T) {
	r := reg(t, world())
	on := kit
	on.Judge = true
	if p := MakePlan(on, r, 8); !reflect.DeepEqual(p.Declare, []string{"judge-1", "nomic-embed-text", "text-a"}) {
		t.Fatalf("judge on: %v", p.Declare)
	}
	if p := MakePlan(kit, r, 8); strings.Contains(strings.Join(p.Declare, " "), "judge-1") {
		t.Fatalf("judge off declares the judge: %v", p.Declare)
	}
	r.Judge = ""
	if p := MakePlan(on, r, 8); len(p.Skipped) != 1 || !strings.Contains(p.Skipped[0].Why, "no judge model") {
		t.Fatalf("no judge in force: %+v", p)
	}
}

// Nothing the chain would refuse is declared: not registered, revoked, within SunsetMargin blocks of its
// sunset. An announced model that is not active yet is declarable, as the chain says (DeclarableAt).
func TestPlanLeavesOutWhatTheChainWouldRefuse(t *testing.T) {
	r := reg(t, world())
	for id, part := range map[string]string{"unknown": "not registered", "gone": "revoked", "old": "sunset", "late": "sunset", "soon": "", "later": ""} {
		p := MakePlan(Wish{Work: []string{id}, Embedder: "nomic-embed-text"}, r, 8)
		declared := slices.Contains(p.Declare, id)
		if part == "" {
			if !declared {
				t.Errorf("%s not declared: %+v", id, p)
			}
			continue
		}
		if declared || len(p.Skipped) != 1 || p.Skipped[0].ID != id || !strings.Contains(p.Skipped[0].Why, part) {
			t.Errorf("%s: %+v, want skipped for %q", id, p, part)
		}
	}
}

// The engine serves the first model of the models= line alone, so the others are skipped and never
// declared: the chain would draw the miner on their jobs and refuse its commit.
func TestPlanDeclaresOnlyTheServedWorkModel(t *testing.T) {
	p := MakePlan(Wish{Work: []string{"text-a", "text-b"}, Embedder: "nomic-embed-text"}, reg(t, world()), 8)
	if !reflect.DeepEqual(p.Declare, []string{"nomic-embed-text", "text-a"}) || len(p.Skipped) != 1 ||
		p.Skipped[0].ID != "text-b" || !strings.Contains(p.Skipped[0].Why, "serves only the first") {
		t.Fatalf("plan %+v", p)
	}
}

// The kit declares the embedder it computes with while it is declarable, never another: when the one in
// force is not the kit's, jobs in flight frozen on the kit's still draw their jury from the lists, so it
// stays, and a note says why no new job draws the miner.
func TestPlanKeepsTheKitEmbedderWhileDeclarable(t *testing.T) {
	r := reg(t, world())
	r.Embedder = "text-b"
	p := MakePlan(kit, r, 8)
	if !reflect.DeepEqual(p.Declare, []string{"nomic-embed-text", "text-a"}) || len(p.Skipped) != 0 ||
		len(p.Notes) != 1 || !strings.Contains(p.Notes[0], `"text-b"`) {
		t.Fatalf("plan %+v", p)
	}
	r.Embedder = ""
	if p := MakePlan(kit, r, 8); !reflect.DeepEqual(p.Declare, []string{"nomic-embed-text", "text-a"}) || len(p.Notes) != 1 {
		t.Fatalf("no embedder in force: %+v", p)
	}
	if p := MakePlan(Wish{Work: []string{"text-a"}, Embedder: "gone"}, r, 8); !reflect.DeepEqual(p.Declare, []string{"text-a"}) ||
		len(p.Skipped) != 1 || p.Skipped[0].ID != "gone" {
		t.Fatalf("revoked kit embedder: %+v", p)
	}
}

// The next announced judge is read from the records (lowest activation above the reading, never revoked,
// a kind written as its name or its number) and declared ahead when the judge role is on, never when off.
func TestPlanDeclaresTheNextJudgeAhead(t *testing.T) {
	f := world()
	f.models = judges
	r := reg(t, f)
	if r.NextJudge != "judge-2" {
		t.Fatalf("next judge %q, want judge-2", r.NextJudge)
	}
	on := kit
	on.Judge = true
	if p := MakePlan(on, r, 8); !reflect.DeepEqual(p.Declare, []string{"judge-1", "judge-2", "nomic-embed-text", "text-a"}) {
		t.Fatalf("judge on: %+v", p)
	}
	if p := MakePlan(kit, r, 8); slices.Contains(p.Declare, "judge-2") {
		t.Fatalf("judge off declares the next judge: %+v", p)
	}
	if r := reg(t, world()); r.NextJudge != "" {
		t.Fatalf("no judge announced, next %q", r.NextJudge)
	}
}

// The earlier judges never revoked stay declared, latest first, after the judge in force: jobs in flight
// frozen on them still draw their jury, and the chain hands the judge back to the latest of them. So a
// judge in force near its sunset leaves the miner declared on the one the chain falls back to.
func TestPlanKeepsTheEarlierJudges(t *testing.T) {
	f := world()
	f.models = pastJudges
	r := reg(t, f)
	if !reflect.DeepEqual(r.PastJudges, []string{"judge-1", "judge-0"}) {
		t.Fatalf("past judges %v, want [judge-1 judge-0]", r.PastJudges)
	}
	on := kit
	on.Judge = true
	p := MakePlan(on, r, 8)
	if !reflect.DeepEqual(p.Declare, []string{"judge-0", "nomic-embed-text", "text-a"}) || len(p.Skipped) != 1 || p.Skipped[0].ID != "judge-1" {
		t.Fatalf("judge in force at its sunset: %+v", p)
	}
	r.Models["judge-1"] = Model{ID: "judge-1", Judge: true, ActivateHeight: 10}
	if p := MakePlan(on, r, 8); !reflect.DeepEqual(p.Declare, []string{"judge-0", "judge-1", "nomic-embed-text", "text-a"}) {
		t.Fatalf("earlier judge kept: %+v", p)
	}
	if p := MakePlan(on, r, 3); !reflect.DeepEqual(p.Declare, []string{"judge-1", "nomic-embed-text", "text-a"}) || p.Skipped[0].ID != "judge-0" {
		t.Fatalf("max 3 keeps the judge in force before the earlier one: %+v", p)
	}
	if p := MakePlan(kit, r, 8); slices.Contains(p.Declare, "judge-0") {
		t.Fatalf("judge off declares an earlier judge: %+v", p)
	}
}

// A list over max_served_models keeps the served model, the embedder and the judge in force first, then
// the next judge; zero declares nothing, as the chain allows nothing.
func TestPlanHoldsToTheMaximum(t *testing.T) {
	f := world()
	f.models = judges
	w := Wish{Work: []string{"text-a"}, Embedder: "nomic-embed-text", Judge: true}
	if p := MakePlan(w, reg(t, f), 3); !reflect.DeepEqual(p.Declare, []string{"judge-1", "nomic-embed-text", "text-a"}) ||
		len(p.Skipped) != 1 || p.Skipped[0].ID != "judge-2" {
		t.Fatalf("max 3: %+v", p)
	}
	if p := MakePlan(w, reg(t, f), 0); len(p.Declare) != 0 || len(p.Skipped) != 4 {
		t.Fatalf("max 0: %+v", p)
	}
}

// A model named twice (the embedder also as the served model) is declared once: the chain refuses a
// duplicate.
func TestPlanDeclaresAnIdOnce(t *testing.T) {
	w := Wish{Work: []string{"nomic-embed-text"}, Embedder: "nomic-embed-text"}
	if p := MakePlan(w, reg(t, world()), 8); !reflect.DeepEqual(p.Declare, []string{"nomic-embed-text"}) {
		t.Fatalf("plan %v", p.Declare)
	}
}

// A pass sends one set-served-models, signed for the miner, with the sorted plan after the miner id, and
// reports the list read again.
func TestPassDeclaresWhatTheChainLacks(t *testing.T) {
	f := world()
	f.after = miner("nomic-embed-text", "text-a")
	d := &Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}
	r := d.Pass(time.Unix(1000, 0))
	if want := [][]string{{"set-served-models", "dm1miner", "nomic-embed-text", "text-a"}}; !reflect.DeepEqual(f.sent, want) {
		t.Fatalf("sent %v, want %v", f.sent, want)
	}
	if r.State != StateDeclared || !reflect.DeepEqual(r.Declared, []string{"nomic-embed-text", "text-a"}) || r.TxHash != hash || r.Next() != RetryEvery {
		t.Fatalf("report %+v", r)
	}
}

// A chain that already lists the plan gets no transaction, and the next pass waits longer.
func TestPassSendsNothingWhenTheChainAgrees(t *testing.T) {
	f := world()
	f.miner = miner("text-a", "nomic-embed-text")
	r := (&Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}).Pass(time.Now())
	if len(f.sent) != 0 || r.State != StateAgreed || r.Next() != AgreedEvery {
		t.Fatalf("sent %v, report %+v", f.sent, r)
	}
}

// A model the chain still lists after its revocation is taken off: the plan replaces the whole list.
func TestPassWithdrawsARevokedModel(t *testing.T) {
	f := world()
	f.miner = miner("gone", "nomic-embed-text", "text-a")
	(&Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}).Pass(time.Now())
	if want := [][]string{{"set-served-models", "dm1miner", "nomic-embed-text", "text-a"}}; !reflect.DeepEqual(f.sent, want) {
		t.Fatalf("sent %v", f.sent)
	}
}

// While the judge role is unread (judge=auto before a reading decides it, run_verb.go::servedWishNow), the judges the
// chain lists for this miner are kept as they are: none is added, none is withdrawn. The rest of the list still
// follows the plan.
func TestPassKeepsTheServedJudgesWhileTheRoleIsUnread(t *testing.T) {
	unread := kit
	unread.JudgeUnread = true
	pass := func(f *fakeChain, w Wish) Report {
		return (&Declarer{Chain: f, ID: "dm1miner", Wish: w, Gate: admitAll{}}).Pass(time.Now())
	}
	// A miner an earlier run seated: its list holds the judge in force, and an unread role keeps it.
	f := world()
	f.miner = miner("judge-1", "nomic-embed-text", "text-a")
	if r := pass(f, unread); len(f.sent) != 0 || r.State != StateAgreed {
		t.Fatalf("an unread role changed a list that holds the judge: sent %v, report %+v", f.sent, r)
	}
	// A miner that never declared the judge: an unread role does not add it.
	f = world()
	f.miner = miner("nomic-embed-text", "text-a")
	if r := pass(f, unread); len(f.sent) != 0 || r.State != StateAgreed {
		t.Fatalf("an unread role added the judge: sent %v, report %+v", f.sent, r)
	}
	// Only the judges are kept: a revoked model still goes, and so does a work model the kit no longer runs, while
	// the judge listed stays.
	f = world()
	f.miner = miner("gone", "text-b", "judge-1", "nomic-embed-text", "text-a")
	pass(f, unread)
	if want := [][]string{{"set-served-models", "dm1miner", "judge-1", "nomic-embed-text", "text-a"}}; !reflect.DeepEqual(f.sent, want) {
		t.Fatalf("sent %v, want %v", f.sent, want)
	}
	// A role read off withdraws the judge, as before.
	f = world()
	f.miner = miner("judge-1", "nomic-embed-text", "text-a")
	pass(f, kit)
	if want := [][]string{{"set-served-models", "dm1miner", "nomic-embed-text", "text-a"}}; !reflect.DeepEqual(f.sent, want) {
		t.Fatalf("off: sent %v, want %v", f.sent, want)
	}
}

// Rule of zero: a read that fails decides nothing and sends nothing, whichever read it is. A failed read
// taken as an empty registry would clear the miner's list.
func TestPassSendsNothingOnAFailedRead(t *testing.T) {
	for name, spoil := range map[string]func(*fakeChain){
		"miner":          func(f *fakeChain) { f.miner = "" },
		"current":        func(f *fakeChain) { f.current = "" },
		"current height": func(f *fakeChain) { f.current = `{"judge":{"model":{"id":"judge-1"}}}` },
		"current judge":  func(f *fakeChain) { f.current = `{"height":"100","judge":{"model":{}}}` },
		"models":         func(f *fakeChain) { f.models = "" },
		"models shape":   func(f *fakeChain) { f.models = `{"models":{"id":"text-a"}}` },
		"model height":   func(f *fakeChain) { f.models = `{"models":[{"id":"text-a","revoked_height":"-1"}]}` },
		"params":         func(f *fakeChain) { f.params = "" },
		"params shape":   func(f *fakeChain) { f.params = `{"max_served_models":"8"}` },
		"served shape":   func(f *fakeChain) { f.miner = `{"miner":{"served":[{"since_height":"3"}]}}` },
		"records behind": func(f *fakeChain) { f.models = `{}` },
		"work in force":  func(f *fakeChain) { f.models = strings.Replace(registry, `"text-a"`, `"text-z"`, 1) },
		"work shape":     func(f *fakeChain) { f.current = `{"height":"100","work":[{"model":{}}]}` },
	} {
		f := world()
		spoil(f)
		r := (&Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}).Pass(time.Now())
		if len(f.sent) != 0 || r.State != StateUnread || r.Why == "" {
			t.Errorf("%s: sent %v, report %+v", name, f.sent, r)
		}
	}
}

// A miner the chain does not know sends nothing: the operator's signature would be refused.
func TestPassWaitsForTheRegistration(t *testing.T) {
	f := world()
	f.miner = `{"absent":true}`
	r := (&Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}).Pass(time.Now())
	if len(f.sent) != 0 || r.State != StateUnregistered {
		t.Fatalf("sent %v, report %+v", f.sent, r)
	}
}

// A refusal, an answer that is no transaction, and a transaction that never lands are all refused, with
// the chain's own words when it gave some.
func TestPassReportsARefusal(t *testing.T) {
	f := world()
	f.txOut = txRefuse
	if r := (&Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}).Pass(time.Now()); r.State != StateRefused || !strings.Contains(r.Why, "is not registered") {
		t.Fatalf("refused: %+v", r)
	}
	f = world()
	f.txOut = "Error: connection refused"
	if r := (&Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}).Pass(time.Now()); r.State != StateRefused {
		t.Fatalf("no transaction: %+v", r)
	}
	f = world()
	f.landed = false
	if r := (&Declarer{Chain: f, ID: "dm1miner", Wish: kit, Gate: admitAll{}}).Pass(time.Now()); r.State != StateRefused {
		t.Fatalf("never landed: %+v", r)
	}
}

// admitAll is a serve gate that serves every model: the declaration's own cases, apart from the gate's.
type admitAll struct{}

func (admitAll) CheckIn(_ Registry, armed bool, role Role, id, _ string) Verdict {
	return Verdict{Model: id, Role: role, Serve: true, Armed: armed}
}

// gateSays serves every model but the ones it names, and records what it was asked.
type gateSays struct {
	refuse map[string]string
	asked  []string
}

func (g *gateSays) CheckIn(_ Registry, armed bool, role Role, id, engineModel string) Verdict {
	g.asked = append(g.asked, fmt.Sprintf("%s:%s:%s:%v", role, id, engineModel, armed))
	if why, ok := g.refuse[id]; ok {
		return Verdict{Model: id, Role: role, Armed: armed, Refusals: []string{why}}
	}
	return Verdict{Model: id, Role: role, Serve: true, Armed: armed}
}

// A model the serve gate refuses is not declared, takes no place in the list, and the report says why; the gate is
// asked on the engine of the model's kind, with the enforcement the parameters read, and never for the embedder.
func TestPassLeavesOutWhatTheMachineCannotServe(t *testing.T) {
	f := world()
	f.models = strings.Replace(registry, `{"id":"nomic-embed-text","activate_height":"10"}`,
		`{"id":"nomic-embed-text","kind":"MODEL_KIND_EMBEDDING","activate_height":"10"}`, 1)
	g := &gateSays{refuse: map[string]string{"text-a": "its weights file is 3 bytes, the registry lists 4 bytes"}}
	on := kit
	on.Judge = true
	r := (&Declarer{Chain: f, ID: "dm1miner", Wish: on, Gate: g}).Pass(time.Now())
	if want := [][]string{{"set-served-models", "dm1miner", "judge-1", "nomic-embed-text"}}; !reflect.DeepEqual(f.sent, want) {
		t.Fatalf("sent %v, want %v", f.sent, want)
	}
	found := false
	for _, s := range r.Skipped {
		found = found || (s.ID == "text-a" && strings.Contains(s.Why, "3 bytes"))
	}
	if !found {
		t.Fatalf("the refusal is not reported: %+v", r.Skipped)
	}
	if want := []string{"work:text-a:text-a:true", "judge:judge-1:judge-1:true"}; !reflect.DeepEqual(g.asked, want) {
		t.Fatalf("gate asked %v, want %v", g.asked, want)
	}
}

// A miner that serves text-a and judge-1 on a chain built before G8 (records without merkle_root nor compute),
// disarmed: both stay declared, with what could not be checked told, and the judge is still the judge.
func TestPassBeforeG8KeepsServedModels(t *testing.T) {
	f := world()
	f.params = `{"params":{"max_served_models":"8"}}`
	pre := `{"id":"text-a","kind":"MODEL_KIND_TEXT","activate_height":"10","engines":["ollama-0.34.4"],` +
		`"artifacts":[{"path":"w.gguf","role":"ARTIFACT_ROLE_WEIGHTS","sha256":"` + strings.Repeat("ab", 32) + `","size_bytes":"100"}]}`
	preJudge := `{"id":"judge-1","kind":"MODEL_KIND_JUDGE","activate_height":"10","engines":["ollama-0.34.4"],` +
		`"artifacts":[{"path":"j.gguf","role":"ARTIFACT_ROLE_WEIGHTS","sha256":"` + strings.Repeat("cd", 32) + `","size_bytes":"100"}]}`
	f.models = `{"models":[` + pre + `,` + preJudge + `,{"id":"nomic-embed-text","kind":"MODEL_KIND_EMBEDDING","activate_height":"10"}]}`
	f.miner = miner("judge-1", "nomic-embed-text", "text-a")
	digests := map[string]string{"text-a": strings.Repeat("ab", 32), "judge-1": strings.Repeat("cd", 32)}
	machine := Machine{Endpoint: "http://engine", ModelsDir: t.TempDir(), Slots: "1", KVCache: "f16"}
	g := &Gate{Work: machine, Judge: machine,
		Version: func(string) (string, error) { return "ollama-0.34.4", nil },
		Weights: func(_, model string) (string, string, string) { return "found", digests[model], "" }}
	if r := reg(t, f); !r.Models["judge-1"].Judge || r.Models["text-a"].Fiche.Unreadable != "" {
		t.Fatalf("registry %+v", r.Models)
	}
	d := &Declarer{Chain: f, ID: "dm1miner", Wish: Wish{Work: []string{"text-a"}, Embedder: "nomic-embed-text", Judge: true}, Gate: g}
	rep := d.Pass(time.Unix(1000, 0))
	for _, id := range []string{"text-a", "judge-1"} {
		if !slices.Contains(rep.Planned, id) {
			t.Fatalf("%s withdrawn: planned %v, skipped %+v, sent %v", id, rep.Planned, rep.Skipped, f.sent)
		}
	}
}
