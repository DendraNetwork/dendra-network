package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogRotationFailureReportsAndStopsGrowth(t *testing.T) {
	f := newFixture(t)
	var output bytes.Buffer
	f.app.out = &output
	path := filepath.Join(f.dir, "alert.log")
	before := bytes.Repeat([]byte("a"), 1<<20+1)
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	// A nonempty directory cannot be replaced by the rotated file.
	if err := os.Mkdir(path+".1", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".1", "blocker"), []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		f.app.logf("retry %d: %s", i, strings.Repeat("x", 1024))
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("failed rotation grew log from %d to %d bytes", len(before), len(after))
	}
	if strings.Count(output.String(), "cannot rotate alert.log") != 10 {
		t.Fatalf("rotation failures were not reported: %s", output.String())
	}
}
