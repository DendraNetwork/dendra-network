//go:build !linux

package hw

// diskFreeMB is not read outside Linux, where the reader runs: null, never 0.
func DiskTotalMiB(dir string) *int64 { return nil }

func diskFreeMB(dir string) *int64 { return nil }
