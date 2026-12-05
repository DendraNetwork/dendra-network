//go:build linux

package confine

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRunningExecutableSHA256(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%x", sha256.Sum256(raw))
	got, err := ExecutableSHA256()
	if err != nil || got != want {
		t.Fatalf("running executable: got %q (%v), want %s", got, err, want)
	}
}

// Simulate an atomic kit update while an old miner is still processing jobs.
func TestExecutableMeasurementSurvivesReplacement(t *testing.T) {
	const env = "DENDRA_TEST_REPLACED_EXECUTABLE"
	if want := os.Getenv(env); want != "" {
		if _, err := io.ReadAll(os.Stdin); err != nil {
			t.Fatal(err)
		}
		got, err := ExecutableSHA256()
		if err != nil || got != want {
			t.Fatalf("measured %s after replacement, running image is %s (%v)", got, want, err)
		}
		return
	}
	raw, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "miner")
	if err := os.WriteFile(path, raw, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(path, "-test.run=^TestExecutableMeasurementSurvivesReplacement$")
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%x", env, sha256.Sum256(raw)))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	ready, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	replacement := path + ".next"
	if err := os.WriteFile(replacement, []byte("next build"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	err = os.Rename(replacement, path)
	ready.Close()
	childErr := cmd.Wait()
	if err != nil || childErr != nil {
		t.Fatalf("replace: %v, running miner: %v\n%s", err, childErr, &out)
	}
}
