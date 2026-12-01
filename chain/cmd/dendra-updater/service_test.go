package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

// TestServiceRefusesWithoutSystemd: a process systemd did not start is refused with the named cause, and
// no pass runs: the service never falls back on another way of running.
func TestServiceRefusesWithoutSystemd(t *testing.T) {
	t.Setenv("INVOCATION_ID", "")
	dir := t.TempDir()
	k := &kit{Dir: dir, Repo: dir}
	var out bytes.Buffer
	if c := serviceRun(k, &out); c != codeRefused {
		t.Fatalf("code %d, want %d", c, codeRefused)
	}
	if !strings.Contains(out.String(), "refused: no-systemd:") {
		t.Fatalf("the cause is not named: %q", out.String())
	}
	if _, err := os.Stat(k.own()); !os.IsNotExist(err) {
		t.Fatal("a pass ran on a host refused for systemd")
	}
}

func TestUnitNeverRoot(t *testing.T) {
	var out bytes.Buffer
	printUnit(&out, "miner", "/k/updater/bin/dendra-updater", "/k")
	u := out.String()
	for _, want := range []string{"User=miner", "ExecStart=/k/updater/bin/dendra-updater run --kit /k", "NoNewPrivileges=yes", "Restart=always"} {
		if !strings.Contains(u, want) {
			t.Errorf("the unit lacks %q", want)
		}
	}
}
