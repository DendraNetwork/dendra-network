package supervise

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

var fast = Policy{First: 10 * time.Millisecond, Max: 40 * time.Millisecond, Reset: time.Hour}

func TestRestartWithDoublingPause(t *testing.T) {
	synctest.Test(t, testRestartWithDoublingPause)
}

func testRestartWithDoublingPause(t *testing.T) {
	var runs atomic.Int32
	s := &Supervisor{Policy: fast, Tick: 5 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var pauses []time.Duration
	tasks := []Task{
		{Name: "core", Core: true, Run: func(ctx context.Context, beat func()) error { <-ctx.Done(); return nil }},
		{Name: "flaky", Run: func(ctx context.Context, beat func()) error {
			n := runs.Add(1)
			for _, st := range s.States() {
				if st.Name == "flaky" && n > 1 {
					pauses = append(pauses, st.Pause)
				}
			}
			if n == 2 {
				panic("second run panics")
			}
			if n >= 5 {
				cancel()
				<-ctx.Done()
				return nil
			}
			return errors.New("fails")
		}},
	}
	if err := s.Run(ctx, tasks); err != nil {
		t.Fatal(err)
	}
	if runs.Load() < 5 {
		t.Fatal("task not restarted", runs.Load())
	}
	want := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond, 40 * time.Millisecond}
	if len(pauses) != len(want) {
		t.Fatal(pauses)
	}
	for i := range want {
		if pauses[i] != want[i] {
			t.Fatalf("pauses %v, want %v", pauses, want)
		}
	}
	for _, st := range s.States() {
		if st.Name == "flaky" && st.Starts != 5 {
			t.Fatal("starts", st.Starts)
		}
	}
}

func TestPauseResetsAfterLongRun(t *testing.T) {
	synctest.Test(t, testPauseResetsAfterLongRun)
}

func testPauseResetsAfterLongRun(t *testing.T) {
	var runs atomic.Int32
	s := &Supervisor{Policy: Policy{First: 10 * time.Millisecond, Max: time.Second, Reset: 30 * time.Millisecond}, Tick: 5 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var last time.Duration
	tasks := []Task{{Name: "t", Run: func(ctx context.Context, beat func()) error {
		n := runs.Add(1)
		if n == 4 {
			for _, st := range s.States() {
				last = st.Pause
			}
			cancel()
			return nil
		}
		if n == 3 {
			time.Sleep(40 * time.Millisecond)
		}
		return errors.New("fails")
	}}}
	_ = s.Run(ctx, tasks)
	if last != 10*time.Millisecond {
		t.Fatal("pause not reset after a long run:", last)
	}
}

func TestCoreExitStopsTheProcess(t *testing.T) {
	s := &Supervisor{Policy: fast, Tick: 5 * time.Millisecond}
	boom := errors.New("boom")
	err := s.Run(context.Background(), []Task{
		{Name: "core", Core: true, Run: func(ctx context.Context, beat func()) error { return boom }},
		{Name: "other", Run: func(ctx context.Context, beat func()) error { <-ctx.Done(); return nil }},
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	err = s.Run(context.Background(), []Task{{Name: "core", Core: true, Run: func(ctx context.Context, beat func()) error { panic("core panics") }}})
	if err == nil || !strings.Contains(err.Error(), "core panics") {
		t.Fatal("core panic not reported", err)
	}
	err = s.Run(context.Background(), []Task{{Name: "core", Core: true, Run: func(ctx context.Context, beat func()) error { return nil }}})
	if !errors.Is(err, ErrCoreExited) {
		t.Fatal("silent core return read as success", err)
	}
}

func TestWatchdogStopsAStuckCore(t *testing.T) {
	synctest.Test(t, testWatchdogStopsAStuckCore)
}

func testWatchdogStopsAStuckCore(t *testing.T) {
	s := &Supervisor{Policy: fast, Tick: 5 * time.Millisecond}
	release := make(chan struct{})
	defer close(release)
	start := time.Now()
	bounded, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	// The stuck core ignores its context, as a real one would: without the watchdog, Run never returns, so
	// the test waits on its own bound and fails instead of hanging.
	result := make(chan error, 1)
	go func() {
		result <- s.Run(bounded, []Task{{Name: "core", Core: true, Watchdog: 50 * time.Millisecond,
			Run: func(ctx context.Context, beat func()) error { beat(); <-release; return nil }}})
	}()
	var err error
	select {
	case err = <-result:
	case <-time.After(3 * time.Second):
		t.Fatal("stuck core not stopped by the watchdog: Run did not return")
	}
	if !errors.Is(err, ErrWatchdog) || time.Since(start) > time.Second {
		t.Fatal("stuck core not stopped by the watchdog", err)
	}
	beating := &Supervisor{Policy: fast, Tick: 5 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err = beating.Run(ctx, []Task{{Name: "core", Core: true, Watchdog: 50 * time.Millisecond,
		Run: func(ctx context.Context, beat func()) error {
			for ctx.Err() == nil {
				beat()
				time.Sleep(5 * time.Millisecond)
			}
			return nil
		}}})
	if err != nil {
		t.Fatal("a beating core was stopped", err)
	}
}

func TestStopIsNotAFailure(t *testing.T) {
	s := New()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Run(ctx, []Task{{Name: "core", Core: true, Run: func(ctx context.Context, beat func()) error { <-ctx.Done(); return nil }}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Run(context.Background(), []Task{{Name: "a", Core: true}, {Name: "a"}}); err == nil {
		t.Fatal("repeated task name accepted")
	}
}
