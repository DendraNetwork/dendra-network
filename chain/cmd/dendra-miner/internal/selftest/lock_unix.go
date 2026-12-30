//go:build unix

package selftest

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// OneAtATime distinguishes lock contention from failure to inspect or acquire the lock.
func OneAtATime(env Env, keydir string) (LockState, func()) {
	path := env["DENDRA_SELFTEST_LOCK"]
	if path == "" {
		if keydir == "" {
			keydir = "/data/keys"
		}
		path = filepath.Join(keydir, ".selftest.lock")
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return Unguarded, func() {}
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 ||
		int(st.Uid) != os.Geteuid() {
		syscall.Close(fd)
		return Unguarded, func() {}
	}
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		syscall.Close(fd)
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
			return Busy, func() {}
		}
		return Unguarded, func() {}
	}
	return Held, func() { syscall.Close(fd) }
}
