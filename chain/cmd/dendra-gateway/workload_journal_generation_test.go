package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func journalTempFiles(t *testing.T, root string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(root, "identity-*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// The first call makes the generation, every later call reads the same one, and no temporary file stays.
func TestJournalGenerationIsMadeOnceAndKept(t *testing.T) {
	root := filepath.Join(t.TempDir(), "workload-receipts")
	first, err := journalGeneration(root)
	if err != nil || !regexp.MustCompile("^[0-9a-f]{32}$").MatchString(first) {
		t.Fatalf("first generation %q: %v", first, err)
	}
	stored, err := os.ReadFile(filepath.Join(root, "generation"))
	if err != nil || string(stored) != first {
		t.Fatalf("stored generation %q: %v", stored, err)
	}
	if again, err := journalGeneration(root); err != nil || again != first {
		t.Fatalf("second generation %q: %v", again, err)
	}
	if left := journalTempFiles(t, root); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// A generation that cannot be read after it was made is refused with the read error itself, never returned empty.
func TestJournalGenerationRefusesAnUnreadableMadeGeneration(t *testing.T) {
	root := t.TempDir()
	// A dangling link reads as missing, so the first read starts the creation, the link keeps the name taken, and the
	// read after the creation fails.
	if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "generation")); err != nil {
		t.Fatal(err)
	}
	id, err := journalGeneration(root)
	if id != "" || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unreadable generation gave %q, %v", id, err)
	}
	if left := journalTempFiles(t, root); len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}
