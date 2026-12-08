package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
)

// judgeRoleReread is how often a judge=auto miner checks its eligibility.
const judgeRoleReread = 10 * time.Minute

// roleGate holds the last measured role and wakes the seat when it changes.
type roleGate struct {
	mu      sync.Mutex
	role    judgerole.Role
	changed chan struct{}
	on      chan struct{}
	started sync.Once
}

func newRoleGate() *roleGate {
	return &roleGate{role: judgerole.Unread, changed: make(chan struct{}), on: make(chan struct{})}
}

// decide applies a measured role. An unread probe leaves the last decision in place.
func (g *roleGate) decide(role judgerole.Role) {
	if role != judgerole.On && role != judgerole.Off {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.role == role {
		return
	}
	g.role = role
	close(g.changed)
	g.changed = make(chan struct{})
	if role == judgerole.On {
		g.started.Do(func() { close(g.on) })
	}
}

// current is the role: unread until it is decided.
func (g *roleGate) current() judgerole.Role {
	role, _ := g.snapshot()
	return role
}

func (g *roleGate) snapshot() (judgerole.Role, <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.role, g.changed
}

// wait blocks until the role is decided (or ctx is done, false) and returns it.
func (g *roleGate) wait(ctx context.Context) (judgerole.Role, bool) {
	// A role decided is returned even when ctx is done too: select would pick either at random.
	r, changed := g.snapshot()
	if r != judgerole.Unread {
		return r, true
	}
	select {
	case <-changed:
		return g.current(), true
	case <-ctx.Done():
		return judgerole.Unread, false
	}
}

// judgeBlock is the judge block of the state document for a judge=auto miner: while the role is unread it carries the
// key "unread" with its reason (a block not read, internal/status::UnreadKey), and once decided it names the role and
// why, and carries no "unread". The fields the seat sets beside it (judge_memory, judge_declaration) are the board's
// and stay.
func judgeBlock(setting string, role judgerole.Role, why string) map[string]any {
	if role == judgerole.Unread {
		return map[string]any{"setting": setting, status.UnreadKey: why}
	}
	return map[string]any{"setting": setting, "role": string(role), "why": why}
}

// judgeRoleTask reads the role of a judge=auto miner at startup and periodically.
// A change is recorded, published and handed to the seat.
//
// A role on that cannot be recorded stays unread: a seat already taken is on only through its record
// (judgerole/decide.go::firstSeat), so the next start must find what this one acted on. A role off that cannot be
// recorded is decided all the same (R246: a judge whose gate turns false loses its declaration, and a failed write
// never keeps it seated): off does not lean on the record, as Decide gives off on a false gate before it reads it.
// The failure is published with the role, and the record is written again every `every` until it holds.
type judgeRoleTask struct {
	read    func() judgerole.Result
	record  func(judgerole.Role) error
	publish func(role judgerole.Role, why string)
	gate    *roleGate
	every   time.Duration
	log     func(string)

	// unrecorded is the role off decided whose record is not written yet, with the reason it was decided on; the
	// task outlives a restart by the supervisor, and the retry with it.
	unrecorded    judgerole.Role
	unrecordedWhy string
}

func (t *judgeRoleTask) run(ctx context.Context, beat func()) error {
	for {
		beat()
		current, res := t.gate.current(), t.read()
		if current == judgerole.Unread || (res.Role != judgerole.Unread && res.Role != current) {
			if res.Role != judgerole.Unread {
				if err := t.record(res.Role); err != nil {
					if res.Role == judgerole.Off {
						t.unrecorded, t.unrecordedWhy = res.Role, res.Why
						res.Why = fmt.Sprintf("%s; the role is applied, but its record was not written (%v): written again every %s", res.Why, err, t.every)
					} else {
						res = judgerole.Result{Role: current, Why: fmt.Sprintf("the role reads %s (%s), but its record was not written (%v): no seat is taken on a role the next start cannot read", res.Role, res.Why, err)}
					}
				} else {
					t.unrecorded, t.unrecordedWhy = "", ""
				}
			}
			t.publish(res.Role, res.Why)
			t.log(fmt.Sprintf("[judge] role %s: %s", res.Role, res.Why))
			t.gate.decide(res.Role)
		} else if t.unrecorded != "" {
			if err := t.record(t.unrecorded); err != nil {
				t.log(fmt.Sprintf("[judge] role %s still not recorded: %v", t.unrecorded, err))
			} else {
				t.publish(t.unrecorded, t.unrecordedWhy)
				t.log(fmt.Sprintf("[judge] role %s recorded: %s", t.unrecorded, t.unrecordedWhy))
				t.unrecorded, t.unrecordedWhy = "", ""
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(t.every):
		}
	}
}

// judgeParts is what one opening of the seat gives the tasks: the seat's start and its pass (the declaration, the
// drain and the epoch), and the memory guard that only the judge role has (nil without it).
type judgeParts struct {
	start func(now time.Time)
	pass  func(now time.Time, registered, roleOn bool)
	watch func(ctx context.Context, beat func()) error
}

// judgeTaskOptions is what the tasks of the judge's seat need.
type judgeTaskOptions struct {
	gate *roleGate
	// auto says the role is read later (judge=auto): the three tasks then exist at once and wait for it. Otherwise
	// the role is decided already, and only the tasks it owns exist: the seat, with the memory guard and the judge
	// for the role on.
	auto       bool
	open       func(role bool) judgeParts
	runJudge   func(ctx context.Context, beat func()) error
	registered func() bool
}

// judgeTasks starts the seat on its first measured role. The memory guard and
// worker start on the first on reading and keep serving juries already drawn
// when a later off reading withdraws the declaration.
func judgeTasks(o judgeTaskOptions) []supervise.Task {
	var once sync.Once
	var parts judgeParts
	opened := func() judgeParts {
		once.Do(func() { parts = o.open(o.auto || o.gate.current() == judgerole.On) })
		return parts
	}
	idle := func(ctx context.Context) error { <-ctx.Done(); return nil }
	seat := supervise.Task{Name: "seat", Run: func(ctx context.Context, beat func()) error {
		_, ok := o.gate.wait(ctx)
		if !ok {
			return nil
		}
		p := opened()
		p.start(time.Now())
		for {
			beat()
			role, changed := o.gate.snapshot()
			p.pass(time.Now(), o.registered(), role == judgerole.On)
			select {
			case <-ctx.Done():
				return nil
			case <-changed:
			case <-time.After(seatEvery):
			}
		}
	}}
	memory := supervise.Task{Name: "judge-memory", Run: func(ctx context.Context, beat func()) error {
		select {
		case <-ctx.Done():
			return nil
		case <-o.gate.on:
		}
		if p := opened(); p.watch != nil {
			return p.watch(ctx, beat)
		}
		return idle(ctx)
	}}
	worker := supervise.Task{Name: "judge", Run: func(ctx context.Context, beat func()) error {
		select {
		case <-ctx.Done():
			return nil
		case <-o.gate.on:
		}
		if p := opened(); p.watch == nil {
			return idle(ctx)
		}
		return o.runJudge(ctx, beat)
	}}
	tasks := []supervise.Task{seat}
	if o.auto || o.gate.current() == judgerole.On {
		tasks = append(tasks, memory, worker)
	}
	return tasks
}
