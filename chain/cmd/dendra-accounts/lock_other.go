//go:build !unix

package main

import "errors"

// holdDataDir cannot lock on this system, so the service does not start on it.
func holdDataDir(string) error {
	return errors.New("the accounts service needs a system with flock to hold its ledger")
}
