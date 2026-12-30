//go:build linux

package confine

import "syscall"

// Linux prctl options from the kernel headers.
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

func setNonDumpable() bool { return prctl(prSetDumpable, 0) }

// Linux applies this flag per thread. Confinement requires every runtime thread to accept it.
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

// disableCoreDumps sets RLIMIT_CORE to zero.
func disableCoreDumps() bool {
	return syscall.Setrlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0}) == nil
}

func lockAllMemory() bool { return syscall.Mlockall(mclCurrent|mclFuture) == nil }

func setUmask() bool { syscall.Umask(0o077); return true }
