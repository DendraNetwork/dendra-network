//go:build unix

package workloadbudget

import (
	"errors"
	"os"
	"syscall"
)

// lockFile holds path until the process ends or the file is closed.
func lockFile(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, errors.New("another process holds it")
		}
		return nil, err
	}
	return f, nil
}
