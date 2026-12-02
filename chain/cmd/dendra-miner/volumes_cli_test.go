package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestVolumesRefusesWhatItCannotWrite: the engine-volumes service of the mainnet kit passes only when every engine
// volume is writable by its user, and refuses root, a missing directory and a directory it cannot write (G76).
func TestVolumesRefusesWhatItCannotWrite(t *testing.T) {
	old := effectiveUID
	t.Cleanup(func() { effectiveUID = old })
	effectiveUID = func() int { return 65532 }

	ok1, ok2 := t.TempDir(), t.TempDir()
	var errb bytes.Buffer
	if code := checkVolumes([]string{ok1, ok2}, &errb); code != 0 {
		t.Fatalf("two writable volumes: exit %d, %s", code, errb.String())
	}
	for _, d := range []string{ok1, ok2} {
		left, _ := os.ReadDir(d)
		if len(left) != 0 {
			t.Fatalf("the check left a file in %s: %v", d, left)
		}
	}

	errb.Reset()
	if code := checkVolumes(nil, &errb); code != exitRefused {
		t.Fatalf("no directory: exit %d, want %d", code, exitRefused)
	}

	errb.Reset()
	missing := filepath.Join(t.TempDir(), "absent")
	if code := checkVolumes([]string{ok1, missing}, &errb); code != exitRefused || !strings.Contains(errb.String(), missing) {
		t.Fatalf("a missing volume: exit %d, %q", code, errb.String())
	}

	errb.Reset()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := checkVolumes([]string{file}, &errb); code != exitRefused || !strings.Contains(errb.String(), "not a directory") {
		t.Fatalf("a file: exit %d, %q", code, errb.String())
	}

	if os.Geteuid() != 0 {
		ro := t.TempDir()
		if err := os.Chmod(ro, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
		errb.Reset()
		if code := checkVolumes([]string{ok1, ro}, &errb); code != exitRefused || !strings.Contains(errb.String(), "remove that model volume") {
			t.Fatalf("a volume it cannot write: exit %d, %q", code, errb.String())
		}
	} else {
		t.Log("run as root: the unwritable directory case is not measured here (root writes through 0555)")
	}

	effectiveUID = func() int { return 0 }
	errb.Reset()
	if code := checkVolumes([]string{ok1}, &errb); code != exitRefused || !strings.Contains(errb.String(), "root") {
		t.Fatalf("run as root: exit %d, %q", code, errb.String())
	}
}
