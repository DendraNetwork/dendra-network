//go:build linux

package main

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func readDiskSpace(path string) (diskSpace, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return diskSpace{}, err
	}
	// WSL 2 exposes Windows drives via DrvFs over 9P. A missing drive can leave
	// a plain directory at the bind source, on the Linux virtual disk.
	if path == windowsDiskProbe && fs.Type != unix.V9FS_MAGIC {
		return diskSpace{}, errors.New("the Windows drive is not mounted")
	}
	info, err := os.Stat(path)
	if err != nil {
		return diskSpace{}, err
	}
	return diskSpace{Free: fs.Bavail * uint64(fs.Frsize), Device: uint64(info.Sys().(*syscall.Stat_t).Dev)}, nil
}
