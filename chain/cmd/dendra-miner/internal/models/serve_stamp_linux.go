//go:build linux

package models

import (
	"os"
	"syscall"
)

// fileStamp is what the stat of a weights file says beside its size and its modification time: its inode and its
// change time (ctime) in nanoseconds. A write, a rename over the file, a new owner or mode and a modification time set
// back each move the change time, which no program can set (serve.go::blobFacts). Zero for a stat that carries
// neither.
func fileStamp(st os.FileInfo) (uint64, int64) {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok || s == nil {
		return 0, 0
	}
	// The conversions hold on every Linux platform, whatever the width of its fields.
	return uint64(s.Ino), int64(s.Ctim.Sec)*1_000_000_000 + int64(s.Ctim.Nsec)
}
