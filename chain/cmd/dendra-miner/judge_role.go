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

// judgeRoleReread is how often the role of a judge=auto miner is read again while it is unread (a chosen bound: the
// reading is cheap, and an unread role holds no seat, so a short wait costs a seat nobody holds yet).
const judgeRoleReread = 10 * time.Minute

// roleGate holds the judge role of this process. It is unread until a reading decides it on or off, and a decided
// role holds for the life of the process, as a pass of deploy/join.sh holds the seat it wrote.
type roleGate struct {
	mu   sync.Mutex
	role judgerole.Role
	done chan struct{}
}

func newRoleGate() *roleGate { return &roleGate{role: judgerole.Unread, done: make(chan struct{})} }

// decide fixes the role. Only on and off are decided, and a role already decided is not changed.
func (g *roleGate) decide(role judgerole.Role) {
	if role != judgerole.On && role != judgerole.Off {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.role != judgerole.Unread {
		return
	}
	g.role = role
	close(g.done)
}

// current is the role: unread until it is decided.
func (g *roleGate) current() judgerole.Role {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.role
}

// wait blocks until the role is decided (or ctx is done, false) and returns it.
func (g *roleGate) wait(ctx context.Context) (judgerole.Role, bool) {
	// A role decided is returned even when ctx is done too: select would pick either at random.
	if r := g.current(); r != judgerole.Unread {
		return r, true
	}
	select {
	case <-g.done:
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

// judgeRoleTask is the task that reads the role of a judge=auto miner: at its start, then every `every` while the
// role is unread. A role read on or off is recorded, published and handed to the gate, which opens the seat.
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
		if t.gate.current() == judgerole.Unread {
			res := t.read()
			if res.Role != judgerole.Unread {
				if err := t.record(res.Role); err != nil {
					if res.Role == judgerole.Off {
						t.unrecorded, t.unrecordedWhy = res.Role, res.Why
						res.Why = fmt.Sprintf("%s; the role is applied, but its record was not written (%v): written again every %s", res.Why, err, t.every)
					} else {
						res = judgerole.Result{Role: judgerole.Unread, Why: fmt.Sprintf("the role reads %s (%s), but its record was not written (%v): no seat is taken on a role the next start cannot read", res.Role, res.Why, err)}
					}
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
		if t.gate.current() != judgerole.Unread && t.unrecorded == "" {
			// Nothing is left to read: the task has no work, and a task that returns is started again.
			<-ctx.Done()
			return nil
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
	pass  func(now time.Time, registered bool)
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

// judgeTasks are the seat, the judge's memory guard and the judge, each opened by the role the gate holds. The seat
// runs for on and for off (off withdraws a declaration it reads); the guard and the judge run for on only. Under an
// unread role none of them starts, and the seat is opened once for the role decided, whichever task asks first.
func judgeTasks(o judgeTaskOptions) []supervise.Task {
	var once sync.Once
	var parts judgeParts
	opened := func(role judgerole.Role) judgeParts {
		once.Do(func() { parts = o.open(role == judgerole.On) })
		return parts
	}
	idle := func(ctx context.Context) error { <-ctx.Done(); return nil }
	seat := supervise.Task{Name: "seat", Run: func(ctx context.Context, beat func()) error {
		role, ok := o.gate.wait(ctx)
		if !ok {
			return nil
		}
		p := opened(role)
		p.start(time.Now())
		return every(ctx, beat, seatEvery, func() { p.pass(time.Now(), o.registered()) })
	}}
	memory := supervise.Task{Name: "judge-memory", Run: func(ctx context.Context, beat func()) error {
		role, ok := o.gate.wait(ctx)
		if !ok {
			return nil
		}
		if p := opened(role); role == judgerole.On && p.watch != nil {
			return p.watch(ctx, beat)
		}
		return idle(ctx)
	}}
	worker := supervise.Task{Name: "judge", Run: func(ctx context.Context, beat func()) error {
		role, ok := o.gate.wait(ctx)
		if !ok {
			return nil
		}
		if p := opened(role); role != judgerole.On || p.watch == nil {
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
