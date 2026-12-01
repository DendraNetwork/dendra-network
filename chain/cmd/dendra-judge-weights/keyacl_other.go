//go:build !linux

package main

import "os"

// readableByOwnerAndMe: POSIX ACLs are read on Linux only (keyacl_linux.go); elsewhere a key the group can read is
// refused.
func readableByOwnerAndMe(string, os.FileMode) bool { return false }
