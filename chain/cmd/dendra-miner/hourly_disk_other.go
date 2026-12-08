//go:build !linux

package main

import "errors"

func readDiskSpace(string) (diskSpace, error) {
	return diskSpace{}, errors.New("the Linux filesystem reading is unavailable")
}
