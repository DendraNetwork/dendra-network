//go:build !unix

package main

import "errors"

// holdQuotaFile cannot lock on this system, so the free budget does not start on it.
func holdQuotaFile(string) error {
	return errors.New("the free budget needs a system with flock to hold its ledger")
}
