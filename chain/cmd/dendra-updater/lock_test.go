package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func contender(t *testing.T, dir string) int {
	t.Helper()
	c := exec.Command(os.Args[0], "-test.run=^TestLockAgainstAnotherUpdater$", "--", dir)
	out, err := c.CombinedOutput()
	if c.ProcessState == nil {
		t.Fatalf("start second updater: %v %s", err, out)
	}
	return c.ProcessState.ExitCode()
}

// deadPid is a pid that names no process now.
func deadPid(t *testing.T) string {
	for p := 4000000; p > 300000; p -= 7919 {
		if !isDir("/proc/" + strconv.Itoa(p)) {
			return strconv.Itoa(p)
		}
	}
	t.Fatal("no free pid found")
	return ""
}

func TestLockAgainstAnotherUpdater(t *testing.T) {
	// Leave the lock behind so the parent can take it over after this process exits.
	if len(os.Args) > 3 && os.Args[2] == "--" {
		rc, _ := (&kitLock{Dir: os.Args[3], Pid: os.Getpid()}).tryLock()
		os.Exit(rc)
	}
	dir := filepath.Join(t.TempDir(), ".kit-update.lock")
	me := &kitLock{Dir: dir, Pid: os.Getpid()}

	// This process holds it: the second updater is refused, then takes it once released.
	if rc, why := me.tryLock(); rc != 0 {
		t.Fatalf("first take: %d %s", rc, why)
	}
	if rc := contender(t, dir); rc != 1 {
		t.Fatalf("the second updater took a lock this process holds: %d", rc)
	}
	if rc, _ := (&kitLock{Dir: dir, Pid: os.Getpid() + 1}).tryLock(); rc != 1 {
		t.Fatalf("another process took a lock this one holds: %d", rc)
	}
	me.release()
	if isDir(dir) {
		t.Fatal("release left the directory")
	}

	// A lock of another process, whose process ended: its pid names no process, and this process takes it over.
	if err := os.Mkdir(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(deadPid(t)+"\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	me = &kitLock{Dir: dir, Pid: os.Getpid()}
	if rc, _ := me.tryLock(); rc != 0 || !me.WasStale {
		t.Fatalf("a dead run's lock was not taken over: rc %d stale %v", rc, me.WasStale)
	}
	if lockPidOf(dir) != strconv.Itoa(os.Getpid()) {
		t.Fatal("the taken-over lock does not name this process")
	}
	// Held by a live process (this one): the second updater does not take it over.
	if rc := contender(t, dir); rc != 1 {
		t.Fatalf("the second updater took over a live lock: %d", rc)
	}
	// A release by another pid does nothing.
	(&kitLock{Dir: dir, Pid: os.Getpid() + 1}).release()
	if !isDir(dir) {
		t.Fatal("a release by another pid removed the lock")
	}
	me.release()

	// The other updater's own lock, left by a dead pid: the second updater takes it over too, the two agree.
	os.Mkdir(dir, 0o777)
	os.WriteFile(filepath.Join(dir, "pid"), []byte(deadPid(t)+"\n"), 0o666)
	if rc := contender(t, dir); rc != 0 {
		t.Fatalf("the second updater did not take over a dead lock: %d", rc)
	}
	// The other updater's process has ended now: its lock is stale for this process.
	me = &kitLock{Dir: dir, Pid: os.Getpid()}
	if rc, _ := me.tryLock(); rc != 0 || !me.WasStale {
		t.Fatalf("the ended other updater's lock: rc %d stale %v", rc, me.WasStale)
	}
	me.release()

	// Older than six hours, whatever its pid: stale.
	os.Mkdir(dir, 0o777)
	os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getppid())+"\n"), 0o666)
	old := time.Now().Add(-7 * time.Hour)
	os.Chtimes(dir, old, old)
	me = &kitLock{Dir: dir, Pid: os.Getpid()}
	if rc, _ := me.tryLock(); rc != 0 || !me.WasStale {
		t.Fatalf("a lock older than six hours: rc %d stale %v", rc, me.WasStale)
	}
	me.release()

	// A claim by another taker in progress: not taken.
	os.Mkdir(dir, 0o777)
	dp := deadPid(t)
	os.WriteFile(filepath.Join(dir, "pid"), []byte(dp+"\n"), 0o666)
	os.WriteFile(filepath.Join(dir, "takeover."+dp), nil, 0o666)
	me = &kitLock{Dir: dir, Pid: os.Getpid()}
	if rc, _ := me.tryLock(); rc != 1 {
		t.Fatalf("a lock under another's claim was taken: %d", rc)
	}
	if rc := contender(t, dir); rc != 1 {
		t.Fatalf("the second updater took a lock under another's claim: %d", rc)
	}
}

func TestBoundedInt(t *testing.T) {
	cases := []struct {
		v        string
		def, max int
		want     int
	}{
		{"", 30, 59, 30}, {"x", 30, 59, 30}, {"-1", 30, 59, 30}, {"007", 30, 59, 7}, {"0", 30, 59, 0},
		{"60", 30, 59, 59}, {"99999999999999999999999", 900, 86400, 86400}, {"86400", 900, 86400, 86400},
	}
	for _, c := range cases {
		if got := boundedInt(c.v, c.def, c.max); got != c.want {
			t.Errorf("boundedInt(%q,%d,%d) = %d, want %d", c.v, c.def, c.max, got, c.want)
		}
	}
}

// TestLockRefreshedWhileHeld: a pass that holds the lock past lockStaleAge (a slow stage) keeps its
// directory's date fresh, so the other updater, which reads that date, does not take it over while
// this process works (first review, C10). Once released, nothing refreshes it.
func TestLockRefreshedWhileHeld(t *testing.T) {
	defer func(d time.Duration) { lockRefreshEvery = d }(lockRefreshEvery)
	lockRefreshEvery = 20 * time.Millisecond
	dir := filepath.Join(t.TempDir(), ".kit-update.lock")
	me := &kitLock{Dir: dir, Pid: os.Getpid()}
	if _, err := me.acquire(time.Second, func(string) {}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-7 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	// Wait for an actual renewal, before the contender can affect the directory.
	deadline := time.Now().Add(10 * time.Second)
	for {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.ModTime().After(old.Add(time.Hour)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the held lock was never refreshed")
		}
		time.Sleep(time.Millisecond)
	}
	if rc := contender(t, dir); rc != 1 {
		t.Fatalf("the second updater took over a lock this process holds and refreshes: %d", rc)
	}
	me.release()
	if isDir(dir) {
		t.Fatal("release left the directory")
	}
}

// TestLockRefreshStopsAtItsCap: past lockRefreshMax the lock's date is no longer refreshed, so a pass that hangs
// past every bound (the join has none, as in kit_update.sh) leaves a lock the second updater takes over 6 h later
// (third review, R1). Before, the refresh had no cap and the lock was held for good.
func TestLockRefreshStopsAtItsCap(t *testing.T) {
	defer func(e, m time.Duration) { lockRefreshEvery, lockRefreshMax = e, m }(lockRefreshEvery, lockRefreshMax)
	lockRefreshEvery, lockRefreshMax = 20*time.Millisecond, 100*time.Millisecond
	dir := filepath.Join(t.TempDir(), ".kit-update.lock")
	me := &kitLock{Dir: dir, Pid: os.Getpid()}
	if _, err := me.acquire(time.Second, func(string) {}); err != nil {
		t.Fatal(err)
	}
	defer me.release()
	select {
	case <-me.done:
	case <-time.After(10 * time.Second):
		t.Fatal("refresh continued past its cap")
	}
	old := time.Now().Add(-7 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if rc := contender(t, dir); rc != 0 {
		t.Fatalf("the second updater did not take over a lock past the refresh's cap: %d", rc)
	}
}
