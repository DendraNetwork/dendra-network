package main

// The lock of the kit, shared with deploy/testnet-miner/node_upgrade_watch.sh and kit_update.sh: one run
// at a time moves the clone. The same directory and the same protocol as kit_update.sh::lock_take,
// kit_update.sh::lock_stale, kit_update.sh::lock_own and kit_update.sh::lock_release, so that a shell run
// and this process exclude each other: the directory $KIT/.kit-update.lock, a pid file inside it created
// with O_EXCL (which run made it is decided there, mkdir decides nothing), and a lock whose run is gone
// (its pid names no process, or the directory is older than six hours) taken over through a claim file
// takeover.<pid> also created with O_EXCL. The bench holds the two texts against each other
// (lock_test.go::TestLockAgainstShell).

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	lockStaleAge = 360 * time.Minute
	claimMaxAge  = time.Minute
)

type kitLock struct {
	Dir      string
	Pid      int
	WasStale bool

	stop, done chan struct{} // the refresh of the directory's date, while acquire holds the lock
}

// lockRefreshEvery: while acquire holds the lock, the directory's date is set to now this often. Every
// run reads a lock older than lockStaleAge as gone (node_upgrade_watch.sh and kit_update.sh by find -mmin
// +360), and a pass that stages an epoch can run longer (a pull, then a build); a run that is gone stops
// refreshing it.
var lockRefreshEvery = 10 * time.Minute

// lockRefreshMax: past this, the date is no longer refreshed, and every run reads the lock as gone
// lockStaleAge later. It is longer than the timeouts of the steps allow a pass (a pull of 2 h and a build of
// 4 h, stage.go), so only a pass that hangs past every bound loses its lock (the re-run of the join has no
// timeout, as in kit_update.sh): a refreshed lock is never held for good (third review, R1).
var lockRefreshMax = 8 * time.Hour

// keepFresh starts the refresh of the lock's date; release stops it.
func (l *kitLock) keepFresh() {
	l.stop, l.done = make(chan struct{}), make(chan struct{})
	go func(stop, done chan struct{}) {
		defer close(done)
		t := time.NewTicker(lockRefreshEvery)
		defer t.Stop()
		until := time.Now().Add(lockRefreshMax)
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if time.Now().After(until) {
					return
				}
				if lockPidOf(l.Dir) == strconv.Itoa(l.Pid) {
					now := time.Now()
					os.Chtimes(l.Dir, now, now)
				}
			}
		}
	}(l.stop, l.done)
}

func lockPidOf(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(b), "\n")
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, line)
}

func olderThan(path string, d time.Duration) bool {
	fi, err := os.Stat(path)
	return err == nil && time.Since(fi.ModTime()) > d
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

// lockStale is kit_update.sh::lock_stale: whether the run that holds dir is gone, and the pid it names.
func lockStale(dir string) (bool, string) {
	p := lockPidOf(dir)
	if olderThan(dir, lockStaleAge) {
		return true, p
	}
	if p != "" && isDir("/proc/self") && !isDir("/proc/"+p) {
		return true, p
	}
	return false, p
}

func createExclusive(path, content string) bool {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return false
	}
	_, werr := f.WriteString(content)
	cerr := f.Close()
	return werr == nil && cerr == nil
}

// tryLock is kit_update.sh::lock_take: 0 held by this process, 1 held by another run, 2 not made (why).
func (l *kitLock) tryLock() (int, string) {
	pid := strconv.Itoa(l.Pid) + "\n"
	for n := 1; n <= 2; n++ {
		err := os.Mkdir(l.Dir, 0o777)
		if err == nil {
			if createExclusive(filepath.Join(l.Dir, "pid"), pid) {
				return 0, ""
			}
			if _, e := os.Lstat(filepath.Join(l.Dir, "pid")); e == nil {
				return 1, ""
			}
			if !isDir(l.Dir) {
				return 1, ""
			}
			if syscall.Access(l.Dir, 2) == nil {
				return 1, ""
			}
			os.Remove(l.Dir)
			return 2, "this account cannot write in the directory it made, so its pid file was not written"
		}
		if isDir(l.Dir) {
			break
		}
		if n == 2 {
			return 2, err.Error()
		}
	}
	stale, stalePid := lockStale(l.Dir)
	if !stale {
		return 1, ""
	}
	name := stalePid
	if name == "" {
		name = "none"
	}
	claim := filepath.Join(l.Dir, "takeover."+name)
	if !createExclusive(claim, "") {
		if olderThan(claim, claimMaxAge) {
			os.Remove(claim)
		}
		return 1, ""
	}
	if lockPidOf(l.Dir) == stalePid && os.WriteFile(filepath.Join(l.Dir, "pid"), []byte(pid), 0o666) == nil {
		os.Remove(claim)
		l.WasStale = true
		return 0, ""
	}
	os.Remove(claim)
	return 1, ""
}

// release is kit_update.sh::lock_release: only while the pid file names this process.
func (l *kitLock) release() {
	if l.stop != nil {
		close(l.stop)
		<-l.done
		l.stop = nil
	}
	if lockPidOf(l.Dir) != strconv.Itoa(l.Pid) {
		return
	}
	aside := fmt.Sprintf("%s.released.%d", l.Dir, l.Pid)
	if os.Rename(l.Dir, aside) == nil {
		os.RemoveAll(aside)
		return
	}
	os.RemoveAll(l.Dir)
}

// errLockHeld is the end of a bounded wait for a lock another run holds.
var errLockHeld = errors.New("held by another run")

// acquire waits for the lock up to wait, polling each second as kit_update.sh does. say is told once
// when the wait starts.
func (l *kitLock) acquire(wait time.Duration, say func(string)) (time.Duration, error) {
	start := time.Now()
	told := false
	for {
		rc, why := l.tryLock()
		switch rc {
		case 0:
			l.keepFresh()
			return time.Since(start), nil
		case 2:
			return 0, fmt.Errorf("the lock %s cannot be made, and no other run holds it: %s", l.Dir, why)
		}
		waited := time.Since(start)
		if waited >= wait {
			return waited, errLockHeld
		}
		if !told {
			say(fmt.Sprintf("[kit-update] another run holds %s (kit_update.sh, node_upgrade_watch.sh or this tool, in progress): this run waits for it, up to %d s.", l.Dir, int(wait.Seconds())))
			told = true
		}
		time.Sleep(time.Second)
	}
}

// boundedInt is kit_update.sh::bounded_int: the value when it is digits only (leading zeros dropped),
// at most max; def otherwise. A number past any integer does not parse, and reads as the cap.
func boundedInt(v string, def, max int) int {
	if v == "" || strings.Trim(v, "0123456789") != "" {
		return def
	}
	if n, err := strconv.Atoi(v); err == nil && n <= max {
		return n
	}
	return max
}
