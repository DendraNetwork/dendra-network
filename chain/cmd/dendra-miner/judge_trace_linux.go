package main

import (
	"encoding/json"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func judgeTraceAppend(path string, d object) error {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var s unix.Stat_t
	if err := unix.Fstat(fd, &s); err != nil {
		return err
	}
	if s.Mode&unix.S_IFMT != unix.S_IFREG || s.Nlink != 1 || s.Uid != uint32(os.Geteuid()) {
		return errors.New("unsafe trace file")
	}
	return json.NewEncoder(f).Encode(d)
}
