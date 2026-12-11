package main

import (
	"os"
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

// kit-fiabilite (kit-tls-s4, audit B2): the verbs that open the keys, `keys`, `judge` and `reveal`, refuse root too,
// before they read an argument or a key: a `docker exec --user 0` or a `run --user 0` of one of them holds the keys
// as root, as a root `run` would. As root the error output is exactly the refusal line, for arguments the verb would
// otherwise answer with a usage or a reading of the keys directory (a verb that printed the line and went on would
// add its own message), and the witness keys directory is never created.
func TestKeyHoldingVerbsRefuseRoot(t *testing.T) {
	old := effectiveUID
	defer func() { effectiveUID = old }()
	witness := filepath.Join(t.TempDir(), "witness-keys")
	cases := []struct {
		name string
		verb func([]string) int
		args [][]string
	}{
		{"keys", keysCLI, [][]string{nil, {"status", witness}, {"list", "--keydir", witness}}},
		{"judge", judgeCLI, [][]string{nil, {"--id", "j1", "--relay", "http://127.0.0.1:1", "--keydir", witness, "--once"}}},
		{"reveal", revealCLI, [][]string{nil, {"--id", "m1", "--relay", "http://127.0.0.1:1", "--keydir", witness, "--once"}}},
	}
	for _, c := range cases {
		for _, args := range c.args {
			effectiveUID = func() int { return 0 }
			var code int
			out := stderrOf(t, func() { code = c.verb(args) })
			want := c.name + " refused: user: dendra-miner " + c.name + " does not run as root (uid 0); run it as the image's user 65532" + string(rune(10))
			if code != exitRefused || out != want {
				t.Errorf("%s %v as root: exit %d, %q; want exit %d and exactly %q", c.name, args, code, out, exitRefused, want)
			}
			if _, err := os.Stat(witness); err == nil {
				t.Errorf("%s %v as root touched the witness keys directory", c.name, args)
			}
			// Not root, the verb goes on past the guard: it says something else (a usage or a keyring refusal).
			effectiveUID = func() int { return 65532 }
			out = stderrOf(t, func() { c.verb(args) })
			if strings.Contains(out, "refused: user:") {
				t.Errorf("%s %v as 65532: %q; the user's refusal must not fire", c.name, args, out)
			}
		}
	}
}
