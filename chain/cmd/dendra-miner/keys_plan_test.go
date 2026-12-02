package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
)

// The compiled judge model the self-test resolves a worker's model to (selftest.DefaultJudgeModel, G106) is the
// judge's own (judge_engine.go::defaultJudgeModel): one text in two packages.
func TestSelftestDefaultJudgeModelIsTheJudges(t *testing.T) {
	if selftest.DefaultJudgeModel != defaultJudgeModel {
		t.Fatalf("selftest.DefaultJudgeModel %q, judge %q", selftest.DefaultJudgeModel, defaultJudgeModel)
	}
}

// keysWorld is a keys directory with its keyring directory and passphrase file named by the environment, as the
// kit's compose file names them; no dendrad is called by the cases below (none of them holds a key).
func keysWorld(t *testing.T) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	keys := filepath.Join(root, "keys")
	ring := filepath.Join(keys, "cosmos")
	if err := os.MkdirAll(ring, 0o700); err != nil {
		t.Fatal(err)
	}
	pass := filepath.Join(root, "passphrase")
	t.Setenv("DENDRA_KEYRING_DIR", ring)
	t.Setenv("DENDRA_KEYRING_PASSPHRASE_FILE", pass)
	t.Setenv("DENDRA_MINER_PASSPHRASE", "")
	return keys, ring, pass
}

func lines(b *bytes.Buffer) []string { return strings.Split(strings.TrimRight(b.String(), "\n"), "\n") }

// G106: `keys plan` on a volume with no key (modea/keyring.py::plan): every line encrypt-keys.sh reads, in order,
// and the application's confirmed address passed through; and a keyring that cannot be listed is unread.
func TestKeysPlanWithoutAKey(t *testing.T) {
	keys, ring, _ := keysWorld(t)
	var out bytes.Buffer
	s := `{"recovery_confirmed_address": "dendra1confirmed"}`
	identity.Plan(keys, &s, &out)
	want := []string{"state=none", "keyring_dir=" + ring, "id=", "passphrase=none", "recovery=absent", "recovery_address=",
		"confirmed_address=dendra1confirmed"}
	if got := lines(&out); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("plan:\n got %q\nwant %q", got, want)
	}
	if err := os.WriteFile(filepath.Join(ring, "keyring-test"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	identity.Plan(keys, nil, &out)
	if got := lines(&out); len(got) != 2 || got[0] != "state=unread" || !strings.HasPrefix(got[1], "why=keyring unreadable: ") {
		t.Fatalf("plan of an unlistable keyring: %q", got)
	}
}

// G106: `keys migrate` refuses, and changes nothing, unless the keyring is test and a usable passphrase file is
// there (modea/keyring.py::migrate); and without --yes it refuses before reading anything.
func TestKeysMigrateRefusals(t *testing.T) {
	keys, ring, pass := keysWorld(t)
	refused := func(what, why string) {
		t.Helper()
		var out bytes.Buffer
		if code := identity.Migrate(keys, &out); code != 2 {
			t.Fatalf("%s: exit %d, want 2: %q", what, code, out.String())
		}
		if got := lines(&out); len(got) != 2 || got[0] != "result=refused" || !strings.HasPrefix(got[1], "why="+why) {
			t.Fatalf("%s: %q, want why=%s...", what, got, why)
		}
	}
	refused("no key", "the keyring state is 'none', not 'test'")
	if err := os.MkdirAll(filepath.Join(ring, "keyring-test"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ring, "keyring-test", "m.info"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("no passphrase file", "no usable passphrase file at "+pass)
	t.Setenv("DENDRA_MINER_PASSPHRASE", "an environment passphrase")
	refused("a passphrase from the environment only", "no usable passphrase file at "+pass)
	t.Setenv("DENDRA_MINER_PASSPHRASE", "")
	if err := os.WriteFile(pass, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("a passphrase under eight characters", "no usable passphrase file at "+pass)
	var out bytes.Buffer
	if code := identity.MigrateRefusedWithoutYes(&out); code != 2 || out.String() != "result=refused\nwhy=migrate changes the keyring: --yes is required\n" {
		t.Fatalf("without --yes: %d %q", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(ring, "keyring-test", "m.info")); err != nil {
		t.Fatalf("a refusal changed the keyring: %v", err)
	}
}
