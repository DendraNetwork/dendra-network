//go:build linux

package models

import (
	"os"
	"syscall"
)

// Include change time so restoring a file's modification time cannot hide a write or replacement.
func fileStamp(st os.FileInfo) (uint64, int64) {
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok || s == nil {
		return 0, 0
	}
	// The conversions hold on every Linux platform, whatever the width of its fields.
	return uint64(s.Ino), int64(s.Ctim.Sec)*1_000_000_000 + int64(s.Ctim.Nsec)
}
