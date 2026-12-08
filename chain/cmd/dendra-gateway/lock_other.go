//go:build !unix

package main

import (
	"errors"
	"os"
)

// holdQuotaFile cannot lock on this system, so the free budget does not start on it.
func holdQuotaFile(string) error {
	return errors.New("the free budget needs a system with flock to hold its ledger")
}

func openFreeKeySeal(string) (*os.File, error) {
	return nil, errors.New("reading the free API key seal requires a system with no-follow file opens")
}

func lockWorkloadJournal(string) (*os.File, bool, error) {
	return nil, false, errors.New("the private workload journal requires file locking")
}

func shareWorkloadJournal(path string) (*os.File, bool, error) { return lockWorkloadJournal(path) }
func lockWorkloadBudget(path string) (*os.File, error) {
	f, _, err := lockWorkloadJournal(path)
	return f, err
}
