package judgerole

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "deploy", "hw_probe.sh")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("deploy/hw_probe.sh not found above the package directory")
		}
		dir = up
	}
}

// needBash is the only reason these benches skip: without bash the scripts cannot be run.
func needBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available: the shipped scripts are not run here")
	}
	return bash
}

func readScript(t *testing.T, root, rel string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.ReplaceAll(string(b), "\r", ""), "\n")
}

// runBash runs script with bash and the environment env on top of a clean one, and returns its output, stderr kept
// apart: a script that writes to stderr or exits badly is not a reading.
func runBash(t *testing.T, bash, script string, env []string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(bash, "-c", script)
	cmd.Env = append([]string{"HOME=" + t.TempDir(), "LC_ALL=C"}, env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("bash did not run: %v", err)
		}
		code = ee.ExitCode()
	}
	return out.String(), errb.String(), code
}

func writeTool(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func ptr(n int64) *int64 { return &n }

func show(p *int64) string {
	if p == nil {
		return "unread"
	}
	return fmt.Sprint(*p)
}
