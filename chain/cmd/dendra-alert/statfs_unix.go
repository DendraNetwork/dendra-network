//go:build unix

package main

import (
	"fmt"
	"os"
	"syscall"
)

func memoryGroupInode(group *os.Root) (uint64, error) {
	info, err := group.Stat(".")
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Ino == 0 {
		return 0, fmt.Errorf("%s has no cgroup inode", group.Name())
	}
	return uint64(st.Ino), nil
}

// statfsPath reads the file system that holds path.
func statfsPath(path string) (diskStat, error) {
	var file syscall.Stat_t
	if err := syscall.Stat(path, &file); err != nil {
		return diskStat{}, fmt.Errorf("stat %s: %v", path, err)
	}
	if file.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return diskStat{}, fmt.Errorf("%s is not a directory", path)
	}
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return diskStat{}, fmt.Errorf("statfs %s: %v", path, err)
	}
	if s.Bsize <= 0 {
		return diskStat{}, fmt.Errorf("statfs %s: no block size", path)
	}
	return diskStat{blockSize: uint64(s.Bsize), blocks: uint64(s.Blocks), free: uint64(s.Bfree), avail: uint64(s.Bavail), device: uint64(file.Dev)}, nil
}
