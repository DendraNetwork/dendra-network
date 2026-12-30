//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
)

func TestSplitSelftestBusy(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DENDRA_SELFTEST_LOCK", filepath.Join(dir, "check"))
	lock, release := selftest.OneAtATime(processEnv(), dir)
	defer release()
	if lock != selftest.Held {
		t.Fatal(lock)
	}
	for _, args := range [][]string{{"--json", "--host"}, {"--deadline-s", "0"}, {"--height-wait", "NaN"}, {"--write",
		"--no-write"}} {
		code, reason := captureMinerCommand(t, selftestCLI, args)
		if code != exitRefused || !strings.Contains(reason, "selftest:") {
			t.Fatalf("%v should fail before locking, got %d %q", args, code, reason)
		}
	}
	out := captureMinerStdout(t, selftestCLI, []string{"--host", "--only", "C1"})
	if out != "DENDRA_SELFTEST_BUSY another self-test is already running in this container\n" {
		t.Fatal(out)
	}
}

func TestSplitProbeModes(t *testing.T) {
	for _, args := range [][]string{
		{"--hw", "--role"}, {"--daily-budget", "--work-model", "--out", t.TempDir()},
		{"--hw", "--work-model"}, {"--daily-budget"}, {"--hw", "--first-install", "--once"},
	} {
		if code := probeCLI(args); code != exitRefused {
			t.Fatal(args, code)
		}
	}
	if code := probeCLI([]string{"--role"}); code != exitUnproven {
		t.Fatal(code)
	}
}

func TestSplitKeyConfirmation(t *testing.T) {
	old := effectiveUID
	effectiveUID = func() int { return 65532 }
	defer func() { effectiveUID = old }()
	defer chaincli.Use(nil)
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	out := captureMinerStdout(t, keysCLI, []string{"migrate", dir})
	if out != "result=refused\nwhy=migrate changes the keyring: --yes is required\n" {
		t.Fatal(out)
	}
	out = captureMinerStdout(t, keysCLI, []string{"add-second", "--keydir", dir, "--name", "test"})
	if out != "result=refused\nwhy=add-second creates a second identity in this keyring: --yes is required\n" {
		t.Fatal(out)
	}
}

func TestSplitProvisionRefusal(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv(config.NodeEnv, "tcp://127.0.0.1:1")
	t.Setenv(config.ChainIDEnv, "")
	chaincli.Use(nil)
	state := filepath.Join(dir, "state")
	flags := map[string]string{"id": "test", "keydir": filepath.Join(dir, "keys"), "state": state}
	if code := keysProvision(flags); code != exitRefused {
		t.Fatal(code)
	}
	data, err := os.ReadFile(state)
	if err != nil || !strings.Contains(string(data), `"phase":"chain not pinned","schema":1}`) {
		t.Fatal(err, string(data))
	}
	if _, err := os.Stat(flags["keydir"]); !os.IsNotExist(err) {
		t.Fatal("key directory touched before pinning", err)
	}
}
