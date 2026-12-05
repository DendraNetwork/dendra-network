//go:build linux

package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

func init() { verbs["node-disk-usage"] = nodeDiskUsage }

// Count allocated blocks in the chain data directory without opening any file.
func nodeDiskUsage(args []string) int {
	if len(args) != 0 {
		return exitRefused
	}
	var blocks int64
	seen := map[[2]uint64]bool{}
	err := filepath.WalkDir("/data/state/data", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Nlink > 1 && !d.IsDir() {
			key := [2]uint64{uint64(st.Dev), st.Ino}
			if seen[key] {
				return nil
			}
			seen[key] = true
		}
		blocks += st.Blocks
		return nil
	})
	if err != nil {
		return exitUnproven
	}
	const file = "/run/dendra-observations/node-kib"
	if err = os.WriteFile(file+".new", []byte(fmt.Sprintln((blocks+1)/2)), 0644); err != nil || os.Rename(file+".new", file) != nil {
		return exitFailed
	}
	return exitStopped
}
