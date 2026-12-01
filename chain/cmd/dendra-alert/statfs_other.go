//go:build !unix

package main

import "errors"

// statfsPath is not available off Unix: the tool runs on the chain host only.
func statfsPath(path string) (diskStat, error) {
	return diskStat{}, errors.New("statfs needs a Unix host")
}
