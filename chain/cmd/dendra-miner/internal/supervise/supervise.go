// Package supervise runs the miner's internal tasks in one process, with the contract of
// docker/entrypoint-services.sh::supervise: a task that returns or panics is restarted after a pause that
// starts at 5 s, doubles up to 300 s, and comes back to 5 s once the task has run 600 s. The core task is
// not restarted: its exit stops the process, and the container's restart policy starts it again (the
// entrypoint's `wait "$MPID"`). The core also has a watchdog (F2 of the kit audit): when its own beat is
// older than its bound, the process stops, which the healthcheck alone never did.
package supervise

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"time"
)

// Policy is the restart pause of a task.
type Policy struct {
	First, Max, Reset time.Duration
}

// DefaultPolicy is the entrypoint's: 5 s, doubled to 300 s, reset after 600 s of running.
var DefaultPolicy = Policy{First: 5 * time.Second, Max: 300 * time.Second, Reset: 600 * time.Second}

// Task is one internal task. Run returns when ctx is done or the task fails; beat marks it alive.
type Task struct {
	Name string
	Core bool
	// Watchdog bounds the age of the core task's last beat; zero is no watchdog.
	Watchdog time.Duration
	Run      func(ctx context.Context, beat func()) error
}

// State is what the supervisor knows of one task.
type State struct {
	Name      string    `json:"name"`
	Core      bool      `json:"core"`
	Running   bool      `json:"running"`
	Starts    int       `json:"starts"`
	StartedAt time.Time `json:"started_at"`
	BeatAt    time.Time `json:"beat_at"`
	// LastExit is the cause of the last exit, as returned or recovered; never a guessed success.
	LastExit   string        `json:"last_exit,omitempty"`
	LastExitAt time.Time     `json:"last_exit_at"`
	NextStart  time.Time     `json:"next_start"`
	Pause      time.Duration `json:"pause_ns"`
}

// ErrWatchdog is the exit of a process whose core task stopped beating.
var ErrWatchdog = errors.New("core task beat older than its watchdog bound")

// ErrCoreExited is the exit of a process whose core task returned without an error while not stopped.
var ErrCoreExited = errors.New("core task returned")

// Supervisor runs tasks and keeps their state.
type Supervisor struct {
	Policy Policy
	// Tick is how often the watchdog looks; zero is one second.
	Tick   time.Duration
	mu     sync.Mutex
	states map[string]*State
	now    func() time.Time
}

// New returns a supervisor with the default policy.
func New() *Supervisor { return &Supervisor{Policy: DefaultPolicy} }

// States returns a copy of every task's state, in no particular order.
func (s *Supervisor) States() []State {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]State, 0, len(s.states))
	for _, st := range s.states {
		out = append(out, *st)
	}
	return out
}

func (s *Supervisor) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Supervisor) update(name string, f func(*State)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s.states[name])
}

// once runs a task once, turning a panic into an error.
func once(ctx context.Context, t Task, beat func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return t.Run(ctx, beat)
}

// Run runs the tasks until ctx is done (nil) or the core task stops (its error, ErrCoreExited, or
// ErrWatchdog). At most one task is the core.
func (s *Supervisor) Run(ctx context.Context, tasks []Task) error {
	s.mu.Lock()
	s.states = map[string]*State{}
	cores := 0
	for _, t := range tasks {
		if t.Core {
			cores++
		}
		if _, dup := s.states[t.Name]; dup || t.Name == "" {
			s.mu.Unlock()
			return fmt.Errorf("task name %q empty or repeated", t.Name)
		}
		s.states[t.Name] = &State{Name: t.Name, Core: t.Core}
	}
	s.mu.Unlock()
	if cores > 1 {
		return errors.New("more than one core task")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	coreDone := make(chan error, 1)
	var wg sync.WaitGroup
	for _, t := range tasks {
		wg.Add(1)
		go func(t Task) {
			defer wg.Done()
			pause := s.Policy.First
			for {
				start := s.clock()
				s.update(t.Name, func(st *State) {
					st.Running, st.Starts, st.StartedAt, st.BeatAt = true, st.Starts+1, start, start
				})
				beat := func() { at := s.clock(); s.update(t.Name, func(st *State) { st.BeatAt = at }) }
				err := once(ctx, t, beat)
				end := s.clock()
				cause := "returned"
				if err != nil {
					cause = err.Error()
				}
				s.update(t.Name, func(st *State) { st.Running, st.LastExit, st.LastExitAt = false, cause, end })
				if ctx.Err() != nil {
					return
				}
				if t.Core {
					if err == nil {
						err = ErrCoreExited
					}
					coreDone <- err
					return
				}
				if end.Sub(start) >= s.Policy.Reset {
					pause = s.Policy.First
				}
				next := end.Add(pause)
				s.update(t.Name, func(st *State) { st.NextStart, st.Pause = next, pause })
				select {
				case <-ctx.Done():
					return
				case <-time.After(pause):
				}
				pause = min(pause*2, s.Policy.Max)
			}
		}(t)
	}
	tick := s.Tick
	if tick == 0 {
		tick = time.Second
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var result error
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case err := <-coreDone:
			result = err
			break loop
		case <-ticker.C:
			for _, t := range tasks {
				if !t.Core || t.Watchdog == 0 {
					continue
				}
				s.mu.Lock()
				st := *s.states[t.Name]
				s.mu.Unlock()
				if st.Running && s.clock().Sub(st.BeatAt) > t.Watchdog {
					result = fmt.Errorf("%w: %s, last beat %s ago", ErrWatchdog, t.Name, s.clock().Sub(st.BeatAt).Round(time.Second))
					break loop
				}
			}
		}
	}
	cancel()
	if result != nil && errors.Is(result, ErrWatchdog) {
		// A core that stopped beating may never return; the process exits without waiting for it.
		return result
	}
	wg.Wait()
	return result
}
