//go:build !windows

package main

func lockJournal(path string) (func(), error) {
	// Lock the journal file itself so links to it share the same lock.
	return lockFile(path)
}
