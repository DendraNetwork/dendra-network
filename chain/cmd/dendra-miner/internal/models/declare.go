package models

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The declaration of the models a miner serves (G8). Once the chain enforces its model registry, a miner is
// drawn on a job only if it listed the job's model and the job's embedder at or before the job's pool anchor
// (x/jobs/keeper/job_models.go::servesWork), and sits on its audit jury only if it listed the job's judge and
// embedder (servesAudit). The list is the chain's, replaced as a whole by `tx jobs set-served-models`
// (x/jobs/keeper/served_models.go::SetServedModels), which refuses the whole list when one id is not
// declarable (servedList).
//
// What the miner runs is its Wish: the model its engine serves, the embedder the kit computes with, and the
// judge when the judge role is on. The declaration reads the registry and lists, of what the miner runs, only
// what the chain would accept; it assumes no list of models of its own.

// Chain is what a declaration reads and signs through; *chaincli.Chain is one.
type Chain interface {
	Read(args ...string) (wire.Object, error)
	Query(sub string, pos ...string) (wire.Object, error)
	Tx(sub string, pos, flags []string) (string, error)
	Fate(out string) (uint64, bool)
}

var _ Chain = (*chaincli.Chain)(nil)

// Wish is what the miner runs.
type Wish struct {
	// Work are the ids of the settings' models= line, in their order. The engine serves the first alone
	// (run_verb.go::legacyEnv sets OLLAMA_MODEL and DENDRA_MODEL_ID to it, and Startup.ForJob answers every
	// job with it), so only the first is declared: a declared model the engine does not serve would draw the
	// miner on jobs whose commit the chain refuses (x/jobs/keeper/job_models.go::commitModelAllowed).
	Work []string
	// Embedder is the embedding model the kit computes with (run_verb.go::deployedEmbedModel).
	Embedder string
	// Judge is the judge role: on runs the judge in force (judge_chain.go::judgeModel reads the same
	// current-models answer first), and so the next announced judge once it is in force.
	Judge bool
	// JudgeUnread says the judge role is not read yet (judge=auto, cmd/dendra-miner/judge_role.go): the judges the
	// chain lists for this miner are kept as they are, none is added and none is withdrawn. Judge is then false.
	JudgeUnread bool
}

// The judge kind of a registry record (x/modelregistry/types/model.pb.go::ModelKind_MODEL_KIND_JUDGE), which
// ReadFiche reads by name or by number.
const judgeKind = modelregistrytypes.ModelKind_MODEL_KIND_JUDGE

// SunsetMargin is the blocks a model must still have before its sunset to be declared: the transaction
// lands after three reads and a gas simulation, often two blocks or more after the reading, and the chain
// refuses the whole list when one id is past its sunset there.
const SunsetMargin = 10

// Model is what the declaration reads of one registry record.
type Model struct {
	ID                           string
	Judge                        bool
	ActivateHeight, SunsetHeight int64
	Revoked                      int64
	// Fiche is the rest of the record (fiche.go), which the serve gate reads.
	Fiche Fiche
}

// Registry is the registry as one declaration reads it: the height of the reading, the judge and the
// embedder in force there ("" for none), the next announced judge ("" for none), and every registered model
// by id.
type Registry struct {
	Height          int64
	Judge, Embedder string
	NextJudge       string
	// PastJudges are the judges already activated by the reading and never revoked, latest activation
	// first: the judge in force among them, and the ones before it that jobs in flight may still be frozen
	// on, or that the chain hands back to when the one in force is revoked or reaches its sunset
	// (x/modelregistry/keeper/is_active.go::CurrentOfKind walks the schedule down).
	PastJudges []string
	Models     map[string]Model
}

// Skip is a model the miner runs and does not declare, and why.
type Skip struct {
	ID  string `json:"id"`
	Why string `json:"why"`
}

// Plan is the list a miner declares, sorted as the chain stores it, what it leaves out, and what the
// operator should know of the reading (Notes).
type Plan struct {
	Declare []string
	Skipped []Skip
	Notes   []string
}

// Declarable mirrors x/modelregistry/types/model.go::DeclarableAt for a transaction that lands within
// SunsetMargin blocks of height h: registered, never revoked, and not past its sunset by then. An announced
// model that is not active yet is declarable, so the kit can declare it while it preloads it. The declaration
// pass and the catalog of `fit` (internal/fit/registry.go) read this one rule.
func (r Registry) Declarable(id string) (bool, string) {
	m, ok := r.Models[id]
	switch {
	case !ok:
		return false, "not registered"
	case m.Revoked != 0:
		return false, fmt.Sprintf("revoked at height %d", m.Revoked)
	case m.SunsetHeight != 0 && r.Height+SunsetMargin >= m.SunsetHeight:
		return false, fmt.Sprintf("at most %d blocks from its sunset at height %d", SunsetMargin, m.SunsetHeight)
	}
	return true, ""
}

// MakePlan decides the list from what the miner runs, the registry and `max_served_models`. The priority,
// when the list would exceed the maximum, is the model the engine serves, then the embedder and the judge
// in force without which no job draws the miner, then the next announced judge, then the earlier judges,
// latest first.
//
// The kit's embedder is declared while it is declarable, whether or not it is the one in force: jobs in
// flight frozen on it still draw their audit jury from the current lists (x/jobs/keeper/audit_committee.go),
// and an embedder announced ahead is declared before it comes into force. The next announced judge is
// declared ahead for the same reason: a job anchored once it is in force draws only jurors that listed it
// at or before the anchor (x/jobs/keeper/job_models.go::servesAudit, pool_freeze.go). The earlier judges
// still declarable stay declared: jobs in flight frozen on them draw their jury from the current lists, and
// the chain hands the judge back to the latest of them when the one in force is revoked or reaches its sunset.
func MakePlan(w Wish, r Registry, max uint64) Plan { return makePlan(w, r, max, nil, nil) }

// makePlan is MakePlan with the serve gate and the list the chain holds: serves, when set, says whether this machine
// can serve a declarable id and why not, and an id it refuses takes no place in the list; served is the chain's list
// for this miner, whose judges an unread role keeps (Wish.JudgeUnread).
func makePlan(w Wish, r Registry, max uint64, serves func(id string) (bool, string), served []string) Plan {
	type want struct{ id, skip string }
	var wants []want
	var p Plan
	if len(w.Work) > 0 {
		wants = append(wants, want{id: w.Work[0]})
	}
	if w.Embedder == "" {
		wants = append(wants, want{skip: "the kit names no embedder"})
	} else {
		wants = append(wants, want{id: w.Embedder})
	}
	switch {
	case r.Embedder == "":
		p.Notes = append(p.Notes, "no embedding model is in force on the chain: no job draws this miner until one is")
	case w.Embedder != "" && r.Embedder != w.Embedder:
		p.Notes = append(p.Notes, fmt.Sprintf("the embedder in force is %q, not the one this kit computes with (%q): no new job draws this miner until they agree", r.Embedder, w.Embedder))
	}
	if w.Judge {
		if r.Judge == "" {
			wants = append(wants, want{skip: "the judge role is on and no judge model is in force on the chain"})
		} else {
			wants = append(wants, want{id: r.Judge})
		}
		if r.NextJudge != "" {
			wants = append(wants, want{id: r.NextJudge})
		}
		for _, id := range r.PastJudges {
			wants = append(wants, want{id: id})
		}
	} else if w.JudgeUnread {
		// No reading has decided the role: what the chain lists stays, so that an unread role neither withdraws a
		// seat taken by an earlier run nor declares one.
		for _, id := range served {
			if r.Models[id].Judge {
				wants = append(wants, want{id: id})
			}
		}
		p.Notes = append(p.Notes, "the judge role is not read yet: the judges the chain lists for this miner are kept, none is added or withdrawn")
	}
	if len(w.Work) > 1 {
		for _, id := range w.Work[1:] {
			wants = append(wants, want{id: id, skip: "the engine serves only the first model of the models= line"})
		}
	}
	seen := map[string]bool{}
	for _, x := range wants {
		if x.skip != "" {
			p.Skipped = append(p.Skipped, Skip{ID: x.id, Why: x.skip})
			continue
		}
		if seen[x.id] {
			continue
		}
		seen[x.id] = true
		if ok, why := r.Declarable(x.id); !ok {
			p.Skipped = append(p.Skipped, Skip{ID: x.id, Why: why})
			continue
		}
		if serves != nil {
			if ok, why := serves(x.id); !ok {
				p.Skipped = append(p.Skipped, Skip{ID: x.id, Why: why})
				continue
			}
		}
		if uint64(len(p.Declare)) >= max {
			p.Skipped = append(p.Skipped, Skip{ID: x.id, Why: fmt.Sprintf("beyond max_served_models (%d)", max)})
			continue
		}
		p.Declare = append(p.Declare, x.id)
	}
	slices.Sort(p.Declare)
	return p
}

// field reads a field of a chain answer under its proto name or its JSON name.
func field(d wire.Object, snake, camel string) any {
	if v, ok := d[snake]; ok {
		return v
	}
	return d[camel]
}

// height reads an int64 height of a chain answer: digits, as a string or a number; absent is the proto3 zero.
func height(d wire.Object, snake, camel string) (int64, error) {
	v := field(d, snake, camel)
	if v == nil {
		return 0, nil
	}
	n, ok := wire.UintValue(v)
	if !ok || n > 1<<62 {
		return 0, fmt.Errorf("%s is not a height: %v", snake, v)
	}
	return int64(n), nil
}

// inForce reads the id of the judge or the embedder of a current-models answer; an absent entry is none.
func inForce(d wire.Object, name string) (string, error) {
	raw, present := d[name]
	if !present || raw == nil {
		return "", nil
	}
	entry := wire.Obj(raw)
	if entry == nil {
		return "", fmt.Errorf("current models unreadable: %s is not an object", name)
	}
	m := wire.Obj(entry["model"])
	if m == nil {
		return "", fmt.Errorf("current models unreadable: %s has no model", name)
	}
	id, ok := m["id"].(string)
	if !ok || strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("current models unreadable: %s has no model id", name)
	}
	return id, nil
}

// ReadRegistry reads the registry: `query modelregistry current-models 0` for the height and the models in
// force, `query modelregistry models` for every record. Any answer it cannot read is an error, never an
// empty registry: a declaration decided on a failed read would clear a miner's list.
func ReadRegistry(c Chain) (Registry, error) {
	cur, err := c.Read("query", "modelregistry", "current-models", "0", "--output", "json")
	if err != nil {
		return Registry{}, fmt.Errorf("current models unread: %w", err)
	}
	var r Registry
	if r.Height, err = height(cur, "height", "height"); err != nil {
		return Registry{}, err
	}
	if r.Height < 1 {
		return Registry{}, fmt.Errorf("current models unreadable: height %d", r.Height)
	}
	if r.Judge, err = inForce(cur, "judge"); err != nil {
		return Registry{}, err
	}
	if r.Embedder, err = inForce(cur, "embedder"); err != nil {
		return Registry{}, err
	}
	all, err := c.Read("query", "modelregistry", "models", "--output", "json")
	if err != nil {
		return Registry{}, fmt.Errorf("registered models unread: %w", err)
	}
	r.Models = map[string]Model{}
	list, ok := all["models"].([]any)
	if raw, present := all["models"]; present && raw != nil && !ok {
		return Registry{}, fmt.Errorf("registered models unreadable: models is not a list")
	}
	for _, x := range list {
		m := wire.Obj(x)
		id, _ := m["id"].(string)
		if m == nil || strings.TrimSpace(id) == "" {
			return Registry{}, fmt.Errorf("registered models unreadable: a record has no id")
		}
		rec := Model{ID: id, Fiche: ReadFiche(m)}
		// A kind this kit does not know leaves the record unreadable (fiche.go), and so never a judge.
		rec.Judge = rec.Fiche.Kind == judgeKind
		if rec.ActivateHeight, err = height(m, "activate_height", "activateHeight"); err != nil {
			return Registry{}, err
		}
		if rec.SunsetHeight, err = height(m, "sunset_height", "sunsetHeight"); err != nil {
			return Registry{}, err
		}
		if rec.Revoked, err = height(m, "revoked_height", "revokedHeight"); err != nil {
			return Registry{}, err
		}
		r.Models[id] = rec
	}
	// The two answers must agree: a model in force that the record list lacks is a node behind or a
	// partial answer, never a registry that dropped it, and a plan decided on it could clear the list.
	work, err := workInForce(cur)
	if err != nil {
		return Registry{}, err
	}
	for _, id := range append(work, r.Judge, r.Embedder) {
		if _, ok := r.Models[id]; id != "" && !ok {
			return Registry{}, fmt.Errorf("registry answers disagree: %s is in force and not among the registered models", id)
		}
	}
	// The next judge is the judge with the lowest activation above the reading, never revoked: the one
	// x/modelregistry/keeper/is_active.go::CurrentOfKind puts in force next, short of a revocation.
	for _, m := range r.Models {
		if m.Judge && m.Revoked == 0 && m.ActivateHeight <= r.Height {
			r.PastJudges = append(r.PastJudges, m.ID)
		}
		if !m.Judge || m.Revoked != 0 || m.ActivateHeight <= r.Height {
			continue
		}
		if next, ok := r.Models[r.NextJudge]; !ok || m.ActivateHeight < next.ActivateHeight ||
			(m.ActivateHeight == next.ActivateHeight && m.ID < next.ID) {
			r.NextJudge = m.ID
		}
	}
	slices.SortFunc(r.PastJudges, func(a, b string) int {
		if d := r.Models[b].ActivateHeight - r.Models[a].ActivateHeight; d != 0 {
			return int(max(-1, min(1, d)))
		}
		return strings.Compare(a, b)
	})
	return r, nil
}

// workInForce reads the ids of the work models in force of a current-models answer; an absent list is none.
func workInForce(d wire.Object) ([]string, error) {
	raw, present := d["work"]
	if !present || raw == nil {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("current models unreadable: work is not a list")
	}
	var ids []string
	for _, x := range list {
		m := wire.Obj(wire.Obj(x)["model"])
		id, _ := m["id"].(string)
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("current models unreadable: a work model has no id")
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// ReadMax reads the jobs parameter `max_served_models`; absent is the proto3 zero, which declares nothing.
func ReadMax(c Chain) (uint64, error) {
	d, err := c.Query("params")
	if err != nil {
		return 0, fmt.Errorf("jobs parameters unread: %w", err)
	}
	p := wire.Obj(d["params"])
	if p == nil {
		return 0, fmt.Errorf("jobs parameters unreadable: no params object")
	}
	v := field(p, "max_served_models", "maxServedModels")
	if v == nil {
		return 0, nil
	}
	n, ok := wire.UintValue(v)
	if !ok {
		return 0, fmt.Errorf("max_served_models is not a whole number: %v", v)
	}
	return n, nil
}

// ReadServed reads the list the chain holds for miner id, sorted; registered is false when the chain does
// not know the miner.
func ReadServed(c Chain, id string) (served []string, registered bool, err error) {
	d, err := c.Query("get-miner", id)
	if err != nil {
		return nil, false, fmt.Errorf("miner record unread: %w", err)
	}
	if absent, _ := d["absent"].(bool); absent {
		return nil, false, nil
	}
	m := wire.Obj(d["miner"])
	if m == nil {
		return nil, false, fmt.Errorf("miner record unreadable: the answer is not a miner record")
	}
	raw := m["served"]
	list, ok := raw.([]any)
	if raw != nil && !ok {
		return nil, false, fmt.Errorf("miner record unreadable: served is not a list")
	}
	for _, x := range list {
		s := wire.Obj(x)
		mid, _ := field(s, "model_id", "modelId").(string)
		if s == nil || mid == "" {
			return nil, false, fmt.Errorf("miner record unreadable: a served entry has no model id")
		}
		served = append(served, mid)
	}
	slices.Sort(served)
	return served, true, nil
}

// The states of a declaration pass, as `status --json` shows them in the models block.
const (
	// StateAgreed: the chain lists exactly what the miner declares.
	StateAgreed = "agreed"
	// StateDeclared: this pass replaced the chain's list, and the transaction landed with code 0.
	StateDeclared = "declared"
	// StateRefused: the transaction was refused, or never landed; the next pass tries again.
	StateRefused = "refused"
	// StateUnread: a read failed, so nothing was decided and nothing was sent.
	StateUnread = "unread"
	// StateUnregistered: the chain does not know the miner yet.
	StateUnregistered = "unregistered"
)

// How long the miner waits before the next pass: a list the chain agrees with is read again every
// AgreedEvery, to follow a revocation, a sunset or a new judge or embedder in force; any other state is read
// again after RetryEvery.
const (
	AgreedEvery = 10 * time.Minute
	RetryEvery  = time.Minute
)

// Report is one declaration pass: the models block of the state document.
type Report struct {
	State string `json:"state"`
	Why   string `json:"why,omitempty"`
	// Wanted is the settings' models= line, Embedder and Judge what the kit runs besides.
	Wanted   []string `json:"wanted"`
	Embedder string   `json:"embedder"`
	Judge    bool     `json:"judge"`
	// Height is the registry reading's; InForce the judge and the embedder in force there.
	Height  int64             `json:"height,omitempty"`
	InForce map[string]string `json:"in_force,omitempty"`
	Max     uint64            `json:"max_served_models"`
	// Declared is the chain's list after this pass, read again after a transaction that landed.
	Declared []string `json:"declared"`
	Planned  []string `json:"planned"`
	Skipped  []Skip   `json:"skipped"`
	Notes    []string `json:"notes,omitempty"`
	TxHash   string   `json:"txhash,omitempty"`
	At       int64    `json:"at"`
}

// Next is the wait before the following pass.
func (r Report) Next() time.Duration {
	if r.State == StateAgreed {
		return AgreedEvery
	}
	return RetryEvery
}

// Servable is the serve gate a declaration asks (serve.go::Gate).
type Servable interface {
	CheckIn(reg Registry, armed bool, role Role, id, engineModel string) Verdict
}

// Declarer keeps the chain's list of the models miner ID serves equal to its plan. Gate is the serve gate: a
// model this machine cannot serve is not declared (nil: the process's gate, ProcessGate).
type Declarer struct {
	Chain Chain
	ID    string
	Wish  Wish
	Gate  Servable
}

// serves is the gate's answer for a declarable id, on the engine its kind runs on: a judge on the judge's, an
// embedder (which no commit names) without a check, any other model on the work engine. The engine serves a
// model under its registry id (run_verb.go::legacyEnv sets OLLAMA_MODEL to it; the judge asks for its id).
func (d *Declarer) serves(reg Registry, armed bool, notes *[]string) func(string) (bool, string) {
	gate := d.Gate
	if gate == nil {
		gate = ProcessGate()
	}
	return func(id string) (bool, string) {
		role := RoleWork
		switch reg.Models[id].Fiche.Kind {
		case modelregistrytypes.ModelKind_MODEL_KIND_EMBEDDING:
			return true, ""
		case modelregistrytypes.ModelKind_MODEL_KIND_JUDGE:
			role = RoleJudge
		}
		v := gate.CheckIn(reg, armed, role, id, id)
		if !v.Serve {
			return false, bounded("this machine cannot serve it: " + strings.Join(v.Refusals, "; "))
		}
		if why := v.Why(); why != "" {
			*notes = append(*notes, why)
		}
		return true, ""
	}
}

func bounded(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200])
	}
	return s
}

// Pass reads the chain, and sends one set-served-models when its list differs from the plan.
func (d *Declarer) Pass(now time.Time) Report {
	rep := Report{Wanted: append([]string{}, d.Wish.Work...), Embedder: d.Wish.Embedder, Judge: d.Wish.Judge,
		Declared: []string{}, Planned: []string{}, Skipped: []Skip{}, At: now.Unix()}
	unread := func(err error) Report {
		rep.State, rep.Why = StateUnread, bounded(err.Error())
		return rep
	}
	served, registered, err := ReadServed(d.Chain, d.ID)
	if err != nil {
		return unread(err)
	}
	if !registered {
		rep.State, rep.Why = StateUnregistered, "the chain does not know miner "+d.ID+" yet"
		return rep
	}
	rep.Declared = append(rep.Declared, served...)
	reg, err := ReadRegistry(d.Chain)
	if err != nil {
		return unread(err)
	}
	rep.Height, rep.InForce = reg.Height, map[string]string{"judge": reg.Judge, "embedder": reg.Embedder, "next_judge": reg.NextJudge}
	if rep.Max, err = ReadMax(d.Chain); err != nil {
		return unread(err)
	}
	var warned []string
	plan := makePlan(d.Wish, reg, rep.Max, d.serves(reg, ReadArmed(d.Chain), &warned), served)
	rep.Planned = append(rep.Planned, plan.Declare...)
	rep.Skipped = append(rep.Skipped, plan.Skipped...)
	rep.Notes = append(plan.Notes, warned...)
	if slices.Equal(plan.Declare, served) {
		rep.State = StateAgreed
		return rep
	}
	out, err := d.Chain.Tx("set-served-models", append([]string{d.ID}, plan.Declare...), nil)
	if err != nil {
		rep.State, rep.Why = StateRefused, bounded("set-served-models not sent: "+err.Error())
		return rep
	}
	doc, code, ok := chaincli.Transaction(out)
	if !ok {
		rep.State, rep.Why = StateRefused, bounded("set-served-models answered no transaction: "+out)
		return rep
	}
	rep.TxHash = wire.Text(doc["txhash"])
	if code != 0 {
		rep.State, rep.Why = StateRefused, bounded("set-served-models refused (code "+strconv.FormatUint(code, 10)+"): "+wire.Text(doc["raw_log"]))
		return rep
	}
	if _, landed := d.Chain.Fate(out); !landed {
		rep.State, rep.Why = StateRefused, "set-served-models did not land with code 0"
		return rep
	}
	rep.State = StateDeclared
	if after, again, err := ReadServed(d.Chain, d.ID); err == nil && again {
		rep.Declared = append([]string{}, after...)
	} else {
		rep.Declared = append([]string{}, plan.Declare...)
		rep.Why = "the list was not read again after the transaction: shown as sent"
	}
	return rep
}
