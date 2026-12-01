//go:build !linux

package models

import "os"

// fileStamp is zero off Linux, where the miner does not run: a measure is then kept by the size and the modification
// time of its file only (serve_stamp_linux.go is the miner's).
func fileStamp(os.FileInfo) (uint64, int64) { return 0, 0 }
