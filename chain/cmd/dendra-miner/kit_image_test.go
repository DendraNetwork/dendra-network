package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestKitImagePermissions(t *testing.T) {
	root := composeRepoRoot(t)
	data, err := os.ReadFile(filepath.Join(root, "docker", "Dockerfile.miner-go"))
	if err != nil {
		t.Fatal(err)
	}
	// Stage the real network files under a temporary build root. Only the version command needs a binary.
	dir := t.TempDir()
	for _, name := range []string{"out/bin", "app-src/built-for"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for from, to := range map[string]string{
		"deploy/networks":        "networks-src",
		"docker/KIT_VERSION":     "app-src/built-for/KIT_VERSION",
		"docker/CONSENSUS_EPOCH": "app-src/built-for/CONSENSUS_EPOCH",
		"docker/RELEASE_SIGNERS": "app-src/RELEASE_SIGNERS",
	} {
		if err := os.Symlink(filepath.Join(root, from), filepath.Join(dir, to)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "out/bin/dendrad"), []byte("#!/bin/sh\necho fixture\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, path := range []string{"out/app", "out/app/networks", "out/app/built-for"} {
			if err := os.Chmod(filepath.Join(dir, path), 0700); err != nil {
				t.Error(err)
			}
		}
	})
	for _, line := range strings.Split(strings.ReplaceAll(string(data), "\\\n", " "), "\n") {
		if strings.HasPrefix(line, "RUN ") && strings.Contains(line, "/out/app/") {
			cmd := exec.CommandContext(t.Context(), "sh", "-ec", strings.ReplaceAll(line[4:], " /", " ./"))
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("image staging failed (%v)\n%s", err, out)
			}
		}
	}
	for name, mode := range map[string]os.FileMode{
		".": 0555, "networks": 0555, "built-for": 0555,
		"networks/mainnet.conf": 0444, "networks/mainnet.conf.sig": 0444,
		"built-for/KIT_VERSION": 0444, "built-for/CONSENSUS_EPOCH": 0444,
		"built-for/DENDRAD_VERSION": 0444, "RELEASE_SIGNERS": 0444,
	} {
		fi, err := os.Stat(filepath.Join(dir, "out/app", name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != mode {
			t.Errorf("%s has mode %o, want %o", name, fi.Mode().Perm(), mode)
		}
	}
}
