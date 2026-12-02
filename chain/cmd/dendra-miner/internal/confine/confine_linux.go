//go:build linux

package confine

import "syscall"

// The Linux prctl options (asm-generic/uapi), the values of modea/confine.py.
const (
	prSetDumpable   = 4
	prSetNoNewPrivs = 38
	mclCurrent      = 1
	mclFuture       = 2
)

func prctl(option, arg uintptr) bool {
	_, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, option, arg, 0, 0, 0, 0)
	return errno == 0
}

// setNonDumpable is modea/confine.py::set_non_dumpable: PR_SET_DUMPABLE 0.
func setNonDumpable() bool { return prctl(prSetDumpable, 0) }

// setNoNewPrivs is modea/confine.py::set_no_new_privs: PR_SET_NO_NEW_PRIVS 1. The flag is a thread's, and a Go
// process has several threads from its start (a Python one has one when the daemon applies it): it is set on
// every thread, or the report says it was not, and why. The Go runtime refuses to call on every thread in a
// binary that links cgo; the image builds without it (CGO_ENABLED=0).
func setNoNewPrivs() (bool, string) {
	_, _, errno := syscall.AllThreadsSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0)
	if errno == syscall.ENOTSUP {
		return false, "this binary links cgo, so the flag cannot be set on every thread; the image is built without cgo"
	}
	if errno != 0 {
		return false, "prctl refused: " + errno.Error()
	}
	return true, ""
}

// disableCoreDumps is modea/confine.py::disable_core_dumps: RLIMIT_CORE 0.
func disableCoreDumps() bool {
	return syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0}) == nil
}

// lockAllMemory is modea/confine.py::lock_all_memory: mlockall(MCL_CURRENT|MCL_FUTURE).
func lockAllMemory() bool { return syscall.Mlockall(mclCurrent|mclFuture) == nil }

func setUmask() bool { syscall.Umask(0o077); return true }
