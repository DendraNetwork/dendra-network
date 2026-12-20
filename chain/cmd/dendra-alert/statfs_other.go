//go:build !unix

package main

import (
	"errors"
	"os"
)

func memoryGroupInode(_ *os.Root) (uint64, error) {
	return 0, errors.New("cgroup memory needs a Unix host")
}

// statfsPath is not available off Unix: the tool runs on the chain host only.
func statfsPath(path string) (diskStat, error) {
	return diskStat{}, errors.New("statfs needs a Unix host")
}
