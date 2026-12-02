package main

// Translated from tests/test_relay_startup_alarm.py: a relay restarted over a store that already
// holds more than the alarm of a kind's budget says so in its startup banner, and a store under
// the alarm starts without it. The Python bench starts the process and reads what it printed; the
// startup function here takes its writers as arguments, so the same lines are read from the same
// code with the buffers in place of the process pipes. The store is filled through the relay's own
// disk store, past the alarm of the compiled floor: the environment can raise the budget and never
// lower it, so the floor is the smallest budget a real process runs with.

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a locked strings.Builder: the startup writes from its goroutine while the test
// reads what has landed so far.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startupBanner runs the startup far enough to print the banner: the serve step blocks, so it runs
// in a goroutine and the test reads the buffers once the banner has landed.
func startupBanner(t *testing.T, env mapGetter, args []string) (out, errOut string) {
	t.Helper()
	var outBuf, errBuf syncBuffer
	done := make(chan struct{})
	go func() {
		// The serve step blocks for the lifetime of the process in production; in the test the
		// goroutine stays on its listener and the test reads what was printed before it.
		_ = run(args, env.Get, &outBuf, &errBuf)
		close(done)
	}()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(outBuf.String(), "listening on") || strings.Contains(errBuf.String(), "[relay] refused") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-done:
		// The startup refused or the listener failed: whatever printed is what the test reads.
	default:
	}
	return outBuf.String(), errBuf.String()
}

func TestStartupAlarmBanner(t *testing.T) {
	// tests/test_relay_startup_alarm.py::test_a_store_reloaded_over_the_alarm_is_named_by_the_
	// startup_banner: 52 records of one MiB pass 80 percent of the 64 MiB floor.
	store := t.TempDir()
	filler, err := openDiskStore(store, []string{"reveal"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 52; i++ {
		key := "job" + pad13(i) + "__dm1alarm"
		if err := filler.write("reveal", key, bytesOf('v', 1<<20), "", 0); err != nil {
			t.Fatal(err)
		}
	}
	out, errOut := startupBanner(t, mapGetter{"DENDRA_RELAY_STORE": store}, []string{"0"})
	banner := out + errOut
	if !strings.Contains(banner, "budget 64 MiB/kind") {
		t.Fatalf("not the compiled floor this case is sized for: %.400s", banner)
	}
	if !strings.Contains(banner, "52 record(s) reloaded") {
		t.Fatalf("the reload count is not there: %.400s", banner)
	}
	if !strings.Contains(banner, "store alarm at startup: kind reveal reloaded at 81% of its budget") {
		t.Fatalf("the banner does not name the alarm: %.900s", banner)
	}
	if strings.Contains(banner, "dm1alarm") {
		t.Fatalf("the banner printed a key: it names categories, never identifiers")
	}
}

func TestStartupUnderTheAlarmIsQuiet(t *testing.T) {
	// tests/test_relay_startup_alarm.py::test_a_store_under_the_alarm_starts_without_it.
	store := t.TempDir()
	filler, err := openDiskStore(store, []string{"reveal"})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := filler.write("reveal", "job"+pad13(i)+"__dm1calm", bytesOf('v', 1<<20), "", 0); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := startupBanner(t, mapGetter{"DENDRA_RELAY_STORE": store}, []string{"0"})
	if !strings.Contains(out, "3 record(s) reloaded") {
		t.Fatalf("the small store did not reload: %s", out)
	}
	if strings.Contains(out, "store alarm") {
		t.Fatalf("a store under the alarm raised it: %s", out)
	}
}

// pad13 is the zero-padded index of a filled key.
func pad13(i int) string {
	s := "0000000000000"
	n := []byte(s + itoa(i))
	return string(n[len(n)-13:])
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var d []byte
	for i > 0 {
		d = append([]byte{byte('0' + i%10)}, d...)
		i /= 10
	}
	return string(d)
}
