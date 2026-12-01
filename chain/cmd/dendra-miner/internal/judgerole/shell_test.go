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

// The helpers of the benches that run the shipped scripts (deploy/join.sh, deploy/hw_probe.sh) on fabricated
// inputs: the repository root, bash, and the extraction of a block of a script by its exact anchor.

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

// anchorAt is the index of the one line that is exactly anchor: none or several is a failure, since a block found
// by a loose anchor is not the block that ships.
func anchorAt(t *testing.T, lines []string, anchor string) int {
	t.Helper()
	at := -1
	for i, l := range lines {
		if l == anchor {
			if at >= 0 {
				t.Fatalf("the anchor %q is on several lines (%d and %d): the block is not told apart", anchor, at+1, i+1)
			}
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("the anchor %q is not in the script: the block this bench stands on moved or changed", anchor)
	}
	return at
}

// maxBlockLines bounds a block: past it the closing `fi` was not the right one.
const maxBlockLines = 70

// extractBlock is the lines from the anchor to the `fi` that closes its `if`, the `if` and `fi` of the lines in
// between counted (an `elif` closes nothing). A block that does not close within maxBlockLines is a failure.
func extractBlock(t *testing.T, lines []string, anchor string) string {
	t.Helper()
	at := anchorAt(t, lines, anchor)
	if !strings.HasPrefix(strings.TrimSpace(lines[at]), "if ") {
		t.Fatalf("the anchor %q is not an `if` line", anchor)
	}
	depth := 0
	for i := at; i < len(lines) && i-at <= maxBlockLines; i++ {
		s := strings.TrimSpace(lines[i])
		switch {
		case strings.HasPrefix(s, "if ") && !strings.HasSuffix(s, "; fi"):
			depth++
		case s == "fi" || strings.HasPrefix(s, "fi;") || strings.HasPrefix(s, "fi "):
			depth--
		}
		if depth == 0 {
			return strings.Join(lines[at:i+1], "\n") + "\n"
		}
	}
	t.Fatalf("the block of %q does not close within %d lines", anchor, maxBlockLines)
	return ""
}

// extractLine is the one line that is exactly anchor.
func extractLine(t *testing.T, lines []string, anchor string) string {
	t.Helper()
	return lines[anchorAt(t, lines, anchor)] + "\n"
}

// extractFunction is the one-line definition that starts with prefix.
func extractFunction(t *testing.T, lines []string, prefix string) string {
	t.Helper()
	at := -1
	for i, l := range lines {
		if strings.HasPrefix(l, prefix) {
			if at >= 0 {
				t.Fatalf("%q starts several lines", prefix)
			}
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("%q starts no line of the script", prefix)
	}
	return lines[at] + "\n"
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

// pathWith is a PATH that names the fake tools first, then the host's.
func pathWith(dirs ...string) string {
	return "PATH=" + strings.Join(append(dirs, os.Getenv("PATH")), ":")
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
