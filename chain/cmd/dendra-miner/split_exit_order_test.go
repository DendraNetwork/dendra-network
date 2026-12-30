package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSplitExitBeforeLock(t *testing.T) {
	dir := t.TempDir()
	for _, extra := range [][]string{nil, {"--drain", "--yes"}, {"--drain", "--signed", "-"}} {
		args := append([]string{"--keydir", dir}, extra...)
		code, reason := captureMinerCommand(t, exitCLI, args)
		if code != exitRefused || !strings.Contains(reason, "choose --drain, --undrain, or --yes") {
			t.Fatalf("%v got %d %q", args, code, reason)
		}
		if _, err := os.Stat(filepath.Join(dir, ".miner-exit.lock")); !os.IsNotExist(err) {
			t.Fatal("touched the key volume before validating the flags", err)
		}
	}
}
