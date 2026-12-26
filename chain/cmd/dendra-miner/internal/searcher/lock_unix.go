//go:build unix

package searcher

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// holdState takes the state folder for this process alone. The lock goes when the process ends, however it ends.
func holdState(folder string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(folder, lockFile), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another searcher uses %s: stop it first, or the two would each count half", folder)
	}
	return func() { f.Close() }, nil
}
