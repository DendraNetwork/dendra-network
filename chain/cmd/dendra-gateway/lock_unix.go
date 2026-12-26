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

// openNoFollow opens a file to read it. It follows no link in the last part of the path, and does not wait on a pipe.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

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

// A released journal lock proves that the previous handler can no longer issue transactions.
func lockWorkloadJournal(path string) (*os.File, bool, error) {
	return flockPath(path, syscall.LOCK_EX|syscall.LOCK_NB)
}

// A shared root lock also excludes a serial gateway from the previous release.
func shareWorkloadJournal(path string) (*os.File, bool, error) {
	return flockPath(path, syscall.LOCK_SH|syscall.LOCK_NB)
}

func lockWorkloadBudget(root string) (*os.File, error) {
	f, err := os.OpenFile(root+"/budget.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func flockPath(path string, mode int) (*os.File, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	if err = syscall.Flock(int(f.Fd()), mode); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK {
			return nil, true, nil
		}
		return nil, false, err
	}
	return f, false, nil
}
