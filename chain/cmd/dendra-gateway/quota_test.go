package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The free-tier counters must survive a restart, and must close rather than reopen when
// unreadable. The four cases are the four of the quota persistence bench, one file at a time.

// newTestQuota is one "restart": a fresh state over the same file, then the load that main
// runs once, before serving.
func newTestQuota(file string, day, ip int64) *quotaState {
	q := newQuotaState(file, day, ip, func(string, ...any) {})
	q.load()
	return q
}

func Test_the_counters_SURVIVE_a_restart_when_a_file_is_configured(t *testing.T) {
	p := filepath.Join(t.TempDir(), "quota.json")
	q := newTestQuota(p, 500000, 50000)
	q.roll()
	q.mu.Lock()
	q.glob = 123456
	q.ip["203.0.113.7"] = 4321
	day := q.day
	q.mu.Unlock()
	q.save()

	q = newTestQuota(p, 500000, 50000)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.glob != 123456 {
		t.Errorf("glob = %d after the restart, want 123456", q.glob)
	}
	if q.ip["203.0.113.7"] != 4321 {
		t.Errorf("per-device counter = %d after the restart, want 4321", q.ip["203.0.113.7"])
	}
	if q.day != day {
		t.Errorf("day = %q after the restart, want %q", q.day, day)
	}
}

func Test_the_first_roll_after_a_restart_does_not_wipe_what_the_load_restored(t *testing.T) {
	// A restored count is worthless without its day: roll runs on the first request, and it
	// resets whenever the stored day differs from today -- the empty day of a fresh state
	// included. The load must bring both back together.
	p := filepath.Join(t.TempDir(), "quota.json")
	q := newTestQuota(p, 500000, 50000)
	q.roll()
	q.mu.Lock()
	q.glob = 999
	q.mu.Unlock()
	q.save()

	q = newTestQuota(p, 500000, 50000)
	q.roll()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.glob != 999 {
		t.Errorf("glob = %d after the restart and the first roll, want 999", q.glob)
	}
}

func Test_an_UNREADABLE_file_keeps_the_tap_closed_THROUGH_the_first_request(t *testing.T) {
	// Fail-closed is a property of the served gateway, not of one function's return. A
	// truncated file (a crash, a full disk) must never grant free service: the very next
	// roll, on the first request, compares days and would zero a counter that had merely been
	// set -- so the assertion is taken after a roll, the only place the property is worth
	// anything.
	p := filepath.Join(t.TempDir(), "quota.json")
	if err := os.WriteFile(p, []byte(`{"day": "2026-01-01", "glob": 12`), 0o600); err != nil {
		t.Fatal(err)
	}
	q := newTestQuota(p, 500000, 50000)
	if q.glob < 500000 {
		t.Fatalf("glob = %d after an unreadable load, want the exhausted counter", q.glob)
	}
	q.roll()
	if q.glob < 500000 {
		t.Fatalf("glob = %d after the first roll, want the tap still closed", q.glob)
	}
}

func Test_WITHOUT_a_configured_file_the_counters_are_MEMORY_ONLY(t *testing.T) {
	// Why the wiring exists: with no path, nothing reads back what was written, and every
	// restart reopens the tap in silence -- which is exactly what the fail-closed branch
	// above was written to prevent, and why a non-local bind refuses to boot without a file.
	q := newQuotaState("", 500000, 50000, func(string, ...any) {})
	q.roll()
	q.mu.Lock()
	q.glob = 555
	q.mu.Unlock()
	q.save() // a no-op without a path

	q = newQuotaState("", 500000, 50000, func(string, ...any) {})
	q.load()
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.glob != 0 {
		t.Errorf("glob = %d in a fresh process, want 0", q.glob)
	}
}

// Test_reserve_bounds_the_tap pins the check the free tier makes before a job: the estimate
// is debited under one lock, the global cap and the per-device cap are both read, and a
// refused reservation leaves the counters untouched.
func Test_reserve_bounds_the_tap(t *testing.T) {
	q := newQuotaState("", 1000, 600, func(string, ...any) {})
	if ok, why := q.reserve("192.0.2.1", 1100); ok {
		t.Error("a reservation above the global cap passed")
	} else if why != "global daily free-tier token quota reached" {
		t.Errorf("reason = %q", why)
	}
	if ok, _ := q.reserve("192.0.2.1", 700); ok {
		t.Error("a reservation above the per-device cap passed")
	}
	q.mu.Lock()
	if q.glob != 0 || q.ip["192.0.2.1"] != 0 {
		t.Errorf("a refused reservation changed the counters: glob=%d ip=%d", q.glob, q.ip["192.0.2.1"])
	}
	q.mu.Unlock()
	if ok, _ := q.reserve("192.0.2.1", 400); !ok {
		t.Error("a reservation within both caps was refused")
	}
	q.settle("192.0.2.1", 400, 50) // the real consumption replaces the estimate
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.glob != 50 || q.ip["192.0.2.1"] != 50 {
		t.Errorf("after the settle: glob=%d ip=%d, want 50 and 50", q.glob, q.ip["192.0.2.1"])
	}
}
