package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelftestVectors(t *testing.T) {
	var out bytes.Buffer
	if c := selftest(&out, nil, checkVector); c != codeOK {
		t.Fatalf("selftest on the real verifier: %d\n%s", c, out.String())
	}
	// A verifier that accepts every release: each vector that must be refused is named as failing.
	var bad bytes.Buffer
	if c := selftest(&bad, nil, func([]byte, string, string, []byte, revocationSet, int64, int64, int64, int64) string { return "" }); c != codeRefused {
		t.Fatalf("selftest on an accept-all verifier: %d", c)
	}
	for _, name := range []string{"key outside the file", "a byte changed", "ecdsa key", "option other than namespaces=", "a revoked tag", "a higher epoch", "names an ecdsa key", "signed only by a revoked key"} {
		if !strings.Contains(bad.String(), name) || !strings.Contains(bad.String(), "FAIL") {
			t.Errorf("the accept-all verifier is not caught on %q:\n%s", name, bad.String())
		}
	}
	lines := strings.Count(bad.String(), "FAIL vector")
	if lines != 8 {
		t.Errorf("an accept-all verifier fails %d vectors, want 8:\n%s", lines, bad.String())
	}
}

// Exercise the command dispatcher in a child because main exits with the result of the check.
func TestInstalledKitCommands(t *testing.T) {
	if len(os.Args) > 2 && os.Args[2] == "--" {
		os.Args = append([]string{os.Args[0]}, os.Args[3:]...)
		main()
		return
	}
	dir := filepath.Join(t.TempDir(), "deploy", "mainnet-miner")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("DENDRA_NETWORK=mainnet\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(want int, kit string, args ...string) string {
		t.Helper()
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestInstalledKitCommands$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "DENDRA_MINER_KIT="+kit)
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
			t.Fatalf("%v: want exit %d, got %v\n%s", args, want, err, out)
		}
		return string(out)
	}
	if out := run(0, "", "selftest"); !strings.Contains(out, "vectors only: no kit named") {
		t.Fatalf("scope of the check is missing: %s", out)
	}
	if out := run(2, dir, "selftest"); !strings.Contains(out, "docker/RELEASE_SIGNERS is not readable") {
		t.Fatalf("missing signers were not reported: %s", out)
	}
	var status struct{ State string }
	out := run(0, "", "--kit", dir, "status", "--json")
	if err := json.Unmarshal([]byte(out), &status); err != nil || status.State != "unmeasured" {
		t.Fatalf("status before the first pass: %s", out)
	}
	if unit := run(0, "", "--kit", dir, "service", "print", "--user", "rig"); !strings.Contains(unit, "User=rig\n") || !strings.Contains(unit, "run --kit "+dir+"\n") {
		t.Fatalf("wrong service account or kit: %s", unit)
	}
}
