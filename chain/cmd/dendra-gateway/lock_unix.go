//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
)

// heldQuotaFiles keeps each lock's descriptor open for the life of the process: closing it, or
// letting the collector finalize it, would release the lock.
var heldQuotaFiles []*os.File

// holdQuotaFile takes an exclusive lock on <quota file>.lock, so that a second gateway on the
// same ledger refuses to start instead of spending the same budget twice. The lock is on a file
// of its own because the quota file itself is replaced by a rename at every save.
func holdQuotaFile(path string) error {
	f, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return fmt.Errorf("the lock of the quota file cannot be opened: %v", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close() // this descriptor holds no lock: nothing is lost
		return fmt.Errorf("the quota file %s is held by another gateway: one gateway per ledger", path)
	}
	heldQuotaFiles = append(heldQuotaFiles, f)
	return nil
}
