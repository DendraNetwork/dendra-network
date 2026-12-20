package main

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func lockJournal(path string) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	// Windows enforces byte-range locks on reads and writes. Lock a byte
	// beyond the journal read limit so the journal can still be read.
	offset := windows.Overlapped{Offset: maxJournalBytes + 1}
	err = windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
	if err != nil {
		_ = file.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errKeyInUse
		}
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &offset)
		_ = file.Close()
	}, nil
}
