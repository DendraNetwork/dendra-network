package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// G76 (audit B2): `run` refuses to start as root, before it reads anything. The image runs as 65532
// (docker/Dockerfile.miner-go, USER nonroot); a compose file or a `docker run --user 0` that undoes it is
// a refusal at startup, not a daemon that holds the keys as root.
func TestRunRefusesRoot(t *testing.T) {
	old := effectiveUID
	defer func() { effectiveUID = old }()
	args := []string{"--config", filepath.Join(t.TempDir(), "absent.conf")}

	effectiveUID = func() int { return 0 }
	var code int
	out := stderrOf(t, func() { code = runCLI(args) })
	if code != exitRefused || !strings.Contains(out, "run refused: user:") {
		t.Fatalf("as root: exit %d, %q; want a refusal naming the user", code, out)
	}

	effectiveUID = func() int { return 65532 }
	out = stderrOf(t, func() { code = runCLI(args) })
	if code != exitRefused || strings.Contains(out, "run refused: user:") || !strings.Contains(out, "run refused: settings") {
		t.Fatalf("as 65532: exit %d, %q; want the settings refusal, not the user's", code, out)
	}
}
