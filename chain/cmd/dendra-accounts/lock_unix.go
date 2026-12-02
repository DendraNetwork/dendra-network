//go:build unix

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// heldLocks keeps each lock's descriptor open for the life of the process: closing it would release the lock.
var heldLocks []*os.File

// holdDataDir takes an exclusive lock on the data folder, so that a second service on the same ledger refuses to
// start instead of counting the same day twice. The lock is a file of its own: the ledger is replaced by a rename at
// every save.
func holdDataDir(dir string) error {
	f, err := os.OpenFile(filepath.Join(dir, "ledger.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("the lock of the ledger cannot be opened: %v", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close() // this descriptor holds no lock: nothing is lost
		return fmt.Errorf("the ledger of %s is held by another service: one service per ledger", dir)
	}
	heldLocks = append(heldLocks, f)
	return nil
}
