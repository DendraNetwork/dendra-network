package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
)

// seatProbe counts what the tasks of the judge's seat do, with no chain behind them.
type seatProbe struct {
	opened          atomic.Int32
	openedRole      atomic.Bool
	starts, passes  atomic.Int32
	watches, judges atomic.Int32
}

func (p *seatProbe) options(gate *roleGate, auto bool) judgeTaskOptions {
	return judgeTaskOptions{gate: gate, auto: auto, registered: func() bool { return true },
		open: func(role bool) judgeParts {
			p.opened.Add(1)
			parts := judgeParts{start: func(time.Time) { p.starts.Add(1) }, pass: func(_ time.Time, _, roleOn bool) {
				p.openedRole.Store(roleOn)
				p.passes.Add(1)
			}}
			if role {
				parts.watch = func(ctx context.Context, beat func()) error { p.watches.Add(1); <-ctx.Done(); return nil }
			}
			return parts
		},
		runJudge: func(ctx context.Context, beat func()) error { p.judges.Add(1); <-ctx.Done(); return nil }}
}

// runTasks runs the tasks as the supervisor does, until stop; each returns when its context is done.
func runTasks(t *testing.T, tasks []supervise.Task) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)
		go func(task supervise.Task) {
			defer wg.Done()
			if err := task.Run(ctx, func() {}); err != nil {
				t.Errorf("task %s: %v", task.Name, err)
			}
		}(task)
	}
	return func() {
		cancel()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("the tasks did not stop with their context")
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not happen", what)
}

func names(tasks []supervise.Task) []string {
	var out []string
	for _, task := range tasks {
		out = append(out, task.Name)
	}
	return out
}

// An unread role runs no seat: nothing is opened, started, passed, watched or judged, so no declaration is made or
// withdrawn while the role is not known.
func TestUnreadRoleRunsNoSeat(t *testing.T) {
	synctest.Test(t, testUnreadRoleRunsNoSeat)
}

func testUnreadRoleRunsNoSeat(t *testing.T) {
	p := &seatProbe{}
	gate := newRoleGate()
	tasks := judgeTasks(p.options(gate, true))
	if got := names(tasks); len(got) != 3 || got[0] != "seat" || got[1] != "judge-memory" || got[2] != "judge" {
		t.Fatalf("judge=auto tasks: %v", got)
	}
	stop := runTasks(t, tasks)
	time.Sleep(150 * time.Millisecond)
	gate.decide(judgerole.Unread) // deciding "unread" decides nothing
	time.Sleep(50 * time.Millisecond)
	stop()
	if p.opened.Load()+p.starts.Load()+p.passes.Load()+p.watches.Load()+p.judges.Load() != 0 {
		t.Fatalf("an unread role ran: opened %d, started %d, passed %d, watched %d, judged %d",
			p.opened.Load(), p.starts.Load(), p.passes.Load(), p.watches.Load(), p.judges.Load())
	}
}

// off runs the seat without the role: it declares nothing and withdraws what it reads. The memory guard and the
// judge have no work, and the seat is opened once, for the role off.
func TestOffRoleRunsTheSeatAlone(t *testing.T) {
	synctest.Test(t, testOffRoleRunsTheSeatAlone)
}

func testOffRoleRunsTheSeatAlone(t *testing.T) {
	p := &seatProbe{}
	gate := newRoleGate()
	stop := runTasks(t, judgeTasks(p.options(gate, true)))
	gate.decide(judgerole.Off)
	eventually(t, "the seat's first pass", func() bool { return p.passes.Load() >= 1 })
	time.Sleep(100 * time.Millisecond)
	stop()
	if p.opened.Load() != 1 || p.openedRole.Load() || p.starts.Load() != 1 {
		t.Fatalf("off: opened %d times (role %v), started %d", p.opened.Load(), p.openedRole.Load(), p.starts.Load())
	}
	if p.watches.Load() != 0 || p.judges.Load() != 0 {
		t.Fatalf("off ran the memory guard %d times and the judge %d times", p.watches.Load(), p.judges.Load())
	}
}

// on runs the three: the seat with the role, the memory guard and the judge.
func TestOnRoleRunsTheSeatTheGuardAndTheJudge(t *testing.T) {
	p := &seatProbe{}
	gate := newRoleGate()
	stop := runTasks(t, judgeTasks(p.options(gate, true)))
	gate.decide(judgerole.On)
	eventually(t, "the three tasks", func() bool { return p.passes.Load() >= 1 && p.watches.Load() == 1 && p.judges.Load() == 1 })
	stop()
	if p.opened.Load() != 1 || !p.openedRole.Load() || p.starts.Load() != 1 {
		t.Fatalf("on: opened %d times (role %v), started %d", p.opened.Load(), p.openedRole.Load(), p.starts.Load())
	}
}

func TestAutomaticRoleRespondsToNewReadings(t *testing.T) {
	synctest.Test(t, testAutomaticRoleRespondsToNewReadings)
}

func testAutomaticRoleRespondsToNewReadings(t *testing.T) {
	var reading atomic.Value
	reading.Store(judgerole.Off)
	gate := newRoleGate()
	probe := &seatProbe{}
	role := &judgeRoleTask{
		gate: gate, every: 10 * time.Millisecond,
		read:    func() judgerole.Result { return judgerole.Result{Role: reading.Load().(judgerole.Role)} },
		record:  func(judgerole.Role) error { return nil },
		publish: func(judgerole.Role, string) {},
		log:     func(string) {},
	}
	tasks := append(judgeTasks(probe.options(gate, true)), supervise.Task{Name: "judge-role", Run: role.run})
	stop := runTasks(t, tasks)
	defer stop()
	eventually(t, "the initial off role", func() bool { return gate.current() == judgerole.Off })
	reading.Store(judgerole.On)
	eventually(t, "the judge started after a new hardware reading", func() bool { return probe.judges.Load() == 1 })
	reading.Store(judgerole.Unread)
	time.Sleep(50 * time.Millisecond)
	if gate.current() != judgerole.On {
		t.Fatal("an unread probe changed a running judge's role")
	}
	reading.Store(judgerole.Off)
	eventually(t, "the role withdrew and the seat observed it", func() bool {
		return gate.current() == judgerole.Off && !probe.openedRole.Load()
	})
	reading.Store(judgerole.On)
	eventually(t, "the recovered role is on again", func() bool { return gate.current() == judgerole.On })
	if probe.judges.Load() != 1 {
		t.Fatalf("the judge worker was restarted while it could still hold juries: %d starts", probe.judges.Load())
	}
}

// A role already decided (judge=on or judge=off) has the tasks it owns and no others, as before judge=auto existed.
func TestExplicitRolesKeepTheirTasks(t *testing.T) {
	for role, want := range map[judgerole.Role]int{judgerole.On: 3, judgerole.Off: 1} {
		gate := newRoleGate()
		gate.decide(role)
		p := &seatProbe{}
		tasks := judgeTasks(p.options(gate, false))
		if len(tasks) != want {
			t.Errorf("judge=%s: tasks %v", role, names(tasks))
		}
		stop := runTasks(t, tasks)
		eventually(t, "the tasks of this role", func() bool {
			return p.passes.Load() >= 1 && (role != judgerole.On || p.judges.Load() == 1)
		})
		stop()
		if (p.judges.Load() == 1) != (role == judgerole.On) {
			t.Errorf("judge=%s ran the judge %d times", role, p.judges.Load())
		}
	}
}

func TestRoleGateDecidesOnlyOnOrOff(t *testing.T) {
	g := newRoleGate()
	g.decide(judgerole.Unread)
	g.decide("maybe")
	if g.current() != judgerole.Unread {
		t.Fatalf("role %s", g.current())
	}
	g.decide(judgerole.Off)
	g.decide(judgerole.On)
	if g.current() != judgerole.On {
		t.Fatalf("a new reading left the role %s", g.current())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if role, ok := g.wait(ctx); !ok || role != judgerole.On {
		t.Fatalf("wait on a decided role: %s %v", role, ok)
	}
	if _, ok := newRoleGate().wait(ctx); ok {
		t.Fatal("wait on an unread role returned with its context done")
	}
}

// An unread role reports its reason. Stable readings need only one record and publication.
func TestRoleReadsContinueWithoutRewritingStableState(t *testing.T) {
	synctest.Test(t, testRoleReadsContinueWithoutRewritingStableState)
}

func testRoleReadsContinueWithoutRewritingStableState(t *testing.T) {
	var reads, records atomic.Int32
	var mu sync.Mutex
	var published []map[string]any
	var recorded []judgerole.Role
	answers := []judgerole.Result{{Role: judgerole.Unread, Why: "the RAM was not read"}, {Role: judgerole.Unread, Why: "the disk was not read"},
		{Role: judgerole.On, Why: "everything reads"}}
	gate := newRoleGate()
	board := status.NewBoard()
	task := &judgeRoleTask{gate: gate, every: 20 * time.Millisecond, log: func(string) {},
		read: func() judgerole.Result {
			n := int(reads.Add(1))
			return answers[min(n, len(answers))-1]
		},
		record: func(r judgerole.Role) error {
			records.Add(1)
			mu.Lock()
			recorded = append(recorded, r)
			mu.Unlock()
			return nil
		},
		publish: func(role judgerole.Role, why string) {
			b := judgeBlock("auto", role, why)
			mu.Lock()
			published = append(published, b)
			mu.Unlock()
			_ = board.Set("judge", b)
		}}
	// The seat's own field sits beside the block and survives each publication.
	_ = board.SetField("judge", "judge_declaration", map[string]any{"at": 1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- task.run(ctx, func() {}) }()
	eventually(t, "the role decided", func() bool { return gate.current() == judgerole.On })
	eventually(t, "a further read after the decision", func() bool { return reads.Load() > 3 })
	func() {
		mu.Lock()
		defer mu.Unlock()
		if len(recorded) != 1 || recorded[0] != judgerole.On || len(published) != 3 {
			t.Fatalf("recorded %v, published %d times", recorded, len(published))
		}
		if published[0]["unread"] != "the RAM was not read" || published[1]["unread"] != "the disk was not read" {
			t.Fatalf("an unread role published %v then %v: the reason must stay while nothing is read", published[0], published[1])
		}
		if _, still := published[2]["unread"]; still || published[2]["role"] != "on" {
			t.Fatalf("a decided role published %v", published[2])
		}
	}()
	d, err := board.Document(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var block map[string]json.RawMessage
	if err := json.Unmarshal(d.Blocks["judge"], &block); err != nil {
		t.Fatal(err)
	}
	if _, still := block["unread"]; still || block["judge_declaration"] == nil {
		t.Fatalf("the judge block is %s", d.Blocks["judge"])
	}
	select {
	case err := <-done:
		t.Fatalf("a task with no work returned (%v): it waits for its context", err)
	case <-time.After(50 * time.Millisecond):
	}
	// A supervisor restart continues the same readings.
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	priorReads := reads.Load()
	again := make(chan error, 1)
	go func() { again <- task.run(ctx2, func() {}) }()
	eventually(t, "a read after restart", func() bool { return reads.Load() > priorReads })
	cancel2()
	<-again
}

// A role that cannot be recorded stays unread: the next start reads the record, and must find what this one acted
// on. Once the record can be written, the next reading decides.
func TestRoleThatCannotBeRecordedStaysUnread(t *testing.T) {
	synctest.Test(t, testRoleThatCannotBeRecordedStaysUnread)
}

func testRoleThatCannotBeRecordedStaysUnread(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	var last atomic.Value
	gate := newRoleGate()
	task := &judgeRoleTask{gate: gate, every: 20 * time.Millisecond, log: func(string) {},
		read: func() judgerole.Result { return judgerole.Result{Role: judgerole.On, Why: "reads on"} },
		record: func(judgerole.Role) error {
			if fail.Load() {
				return errors.New("disk full")
			}
			return nil
		},
		publish: func(role judgerole.Role, why string) { last.Store(judgeBlock("auto", role, why)) }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { task.run(ctx, func() {}); close(done) }()
	eventually(t, "the unread publication", func() bool { return last.Load() != nil })
	time.Sleep(60 * time.Millisecond)
	if gate.current() != judgerole.Unread {
		t.Fatal("a role that was not recorded was decided")
	}
	if _, unread := last.Load().(map[string]any)["unread"]; !unread {
		t.Fatalf("block %v", last.Load())
	}
	fail.Store(false)
	eventually(t, "the role decided once recorded", func() bool { return gate.current() == judgerole.On })
	cancel()
	<-done
}

// R246: a role read off withdraws even when its record cannot be written. Off does not lean on the record (Decide
// gives off on a false gate before it reads the record), so the next start decides it again; holding it unread
// would keep a judge seated whose gate says no. The failure is published, the record is written again every period,
// and once written the publication drops the failure.
func TestOffThatCannotBeRecordedStillWithdraws(t *testing.T) {
	synctest.Test(t, testOffThatCannotBeRecordedStillWithdraws)
}

func testOffThatCannotBeRecordedStillWithdraws(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	var tries atomic.Int32
	var mu sync.Mutex
	var published []map[string]any
	var recorded []judgerole.Role
	gate := newRoleGate()
	task := &judgeRoleTask{gate: gate, every: 20 * time.Millisecond, log: func(string) {},
		read: func() judgerole.Result { return judgerole.Result{Role: judgerole.Off, Why: "the gate says no"} },
		record: func(r judgerole.Role) error {
			tries.Add(1)
			if fail.Load() {
				return errors.New("disk full")
			}
			mu.Lock()
			recorded = append(recorded, r)
			mu.Unlock()
			return nil
		},
		publish: func(role judgerole.Role, why string) {
			mu.Lock()
			published = append(published, judgeBlock("auto", role, why))
			mu.Unlock()
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { task.run(ctx, func() {}); close(done) }()
	eventually(t, "off decided while its record fails", func() bool { return gate.current() == judgerole.Off })
	s, err := config.Parse("dendra-miner.conf", []byte("network=bench"+NL+"models=text-a"+NL+"judge=auto"+NL))
	if err != nil {
		t.Fatal(err)
	}
	if w := servedWishNow(s, gate); w.Judge || w.JudgeUnread {
		t.Fatalf("an off role keeps the judge served: %+v", w)
	}
	eventually(t, "the record written again", func() bool { return tries.Load() >= 3 })
	mu.Lock()
	first := published[0]
	mu.Unlock()
	if first["role"] != "off" || !strings.Contains(fmt.Sprint(first["why"]), "disk full") {
		t.Fatalf("the failure is not published: %v", first)
	}
	fail.Store(false)
	eventually(t, "the record written", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(recorded) == 1
	})
	eventually(t, "the failure dropped", func() bool {
		mu.Lock()
		defer mu.Unlock()
		last := published[len(published)-1]
		return last["role"] == "off" && last["why"] == "the gate says no"
	})
	n := tries.Load()
	time.Sleep(80 * time.Millisecond)
	if tries.Load() != n || recorded[0] != judgerole.Off {
		t.Fatalf("written %v, then tried again %d times", recorded, tries.Load()-n)
	}
	cancel()
	<-done
}

// The judge block names the setting, and the reason while the role is unread.
func TestJudgeBlock(t *testing.T) {
	u := judgeBlock("auto", judgerole.Unread, "no reading")
	if u["unread"] != "no reading" || u["setting"] != "auto" || u["role"] != nil {
		t.Fatalf("%v", u)
	}
	off := judgeBlock("auto", judgerole.Off, "too small")
	if _, has := off["unread"]; has || off["role"] != "off" || off["why"] != "too small" {
		t.Fatalf("%v", off)
	}
}

// The whole path under the supervisor: unread, read again, then the seat opens for the role read.
func TestSupervisedRoleOpensTheSeatWhenRead(t *testing.T) {
	p := &seatProbe{}
	gate := newRoleGate()
	var reads atomic.Int32
	third := make(chan struct{})
	allow := make(chan struct{})
	task := &judgeRoleTask{gate: gate, every: 30 * time.Millisecond, log: func(string) {},
		read: func() judgerole.Result {
			if reads.Add(1) < 3 {
				return judgerole.Result{Role: judgerole.Unread, Why: "not yet"}
			}
			if reads.Load() == 3 {
				close(third)
				<-allow
			}
			return judgerole.Result{Role: judgerole.Off, Why: "a reading says no"}
		},
		record:  func(judgerole.Role) error { return nil },
		publish: func(judgerole.Role, string) {}}
	tasks := append([]supervise.Task{{Name: "judge-role", Run: task.run}}, judgeTasks(p.options(gate, true))...)
	sup := supervise.New()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx, tasks) }()
	select {
	case <-third:
	case <-time.After(30 * time.Second):
		close(allow)
		cancel()
		t.Fatal("no third reading")
	}
	opened := p.opened.Load()
	close(allow)
	if opened != 0 {
		cancel()
		t.Fatal("the seat opened before the role was read")
	}
	eventually(t, "the seat's pass", func() bool { return p.passes.Load() >= 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if p.judges.Load() != 0 || p.openedRole.Load() {
		t.Fatal("a role read off opened the judge")
	}
}

// NL ends a line of a settings file.
const NL = "\n"

// The judge's engine is named for judge=on and judge=auto (an auto role read on needs it, and the readers that
// build their view of the engines once look at the environment first), and not for judge=off.
func TestLegacyEnvNamesTheJudgeEngineUnlessOff(t *testing.T) {
	for judge, want := range map[string]bool{"on": true, "auto": true, "off": false} {
		s, err := config.Parse("dendra-miner.conf", []byte("network=bench"+NL+"models=text-a"+NL+"judge="+judge+NL))
		if err != nil {
			t.Fatal(err)
		}
		_, has := legacyEnv(s, &config.Network{Name: "bench"})["DENDRA_JUDGE_ENDPOINT"]
		if has != want {
			t.Errorf("judge=%s: DENDRA_JUDGE_ENDPOINT set %v, want %v", judge, has, want)
		}
	}
}

// What the miner declares follows the role once it is read: judge=auto declares the judge only when it reads on, and
// keeps what the chain lists while the role is unread.
func TestServedWishFollowsTheRoleRead(t *testing.T) {
	s, err := config.Parse("dendra-miner.conf", []byte("network=bench"+NL+"models=text-a"+NL+"judge=auto"+NL))
	if err != nil {
		t.Fatal(err)
	}
	if servedWishFor(s, false).Judge || !servedWishFor(s, true).Judge || servedWish(s).Judge {
		t.Fatal("the declaration does not follow the role")
	}
	// The pass of the models reads the role of this process: unread keeps the judges the chain lists (JudgeUnread),
	// off declares none, on declares the judge.
	gate := newRoleGate()
	if w := servedWishNow(s, gate); w.Judge || !w.JudgeUnread {
		t.Fatalf("judge=auto, role unread: %+v, want the listed judges kept", w)
	}
	gate.decide(judgerole.Off)
	if w := servedWishNow(s, gate); w.Judge || w.JudgeUnread {
		t.Fatalf("judge=auto, role off: %+v, want no judge", w)
	}
	gate = newRoleGate()
	gate.decide(judgerole.On)
	if w := servedWishNow(s, gate); !w.Judge || w.JudgeUnread {
		t.Fatalf("judge=auto, role on: %+v, want the judge", w)
	}
	for judge, want := range map[string]bool{"on": true, "off": false} {
		s, err := config.Parse("dendra-miner.conf", []byte("network=bench"+NL+"models=text-a"+NL+"judge="+judge+NL))
		if err != nil {
			t.Fatal(err)
		}
		if w := servedWishNow(s, newRoleGate()); w.Judge != want || w.JudgeUnread {
			t.Errorf("judge=%s: %+v, want the judge %v and nothing kept as unread", judge, w, want)
		}
	}
}

// off runs no memory guard and no judge even where the seat it opened has a memory guard: the role decides, not
// whether judgeseat.For gave a watcher.
func TestOffRoleRunsNoJudgeWhateverTheSeatGives(t *testing.T) {
	synctest.Test(t, testOffRoleRunsNoJudgeWhateverTheSeatGives)
}

func testOffRoleRunsNoJudgeWhateverTheSeatGives(t *testing.T) {
	p := &seatProbe{}
	gate := newRoleGate()
	o := p.options(gate, true)
	open := o.open
	o.open = func(role bool) judgeParts {
		parts := open(role)
		parts.watch = func(ctx context.Context, beat func()) error { p.watches.Add(1); <-ctx.Done(); return nil }
		return parts
	}
	stop := runTasks(t, judgeTasks(o))
	gate.decide(judgerole.Off)
	eventually(t, "the seat's first pass", func() bool { return p.passes.Load() >= 1 })
	time.Sleep(100 * time.Millisecond)
	stop()
	if p.watches.Load() != 0 || p.judges.Load() != 0 {
		t.Fatalf("off ran the memory guard %d times and the judge %d times", p.watches.Load(), p.judges.Load())
	}
}
