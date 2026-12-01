package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/supervise"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

func TestRunRefusesAtStartup(t *testing.T) {
	dir := t.TempDir()
	networks := filepath.Join(dir, "networks")
	keys := filepath.Join(dir, "keys")
	for _, d := range []string{networks, keys} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	conf := filepath.Join(dir, "dendra-miner.conf")
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--config", conf, "--networks", networks, "--keydir", keys, "--status", filepath.Join(dir, "status.json")}
	// The serve guard reads an engine; these refusals all come before it, and one that reached it would pass.
	old := serveGuard
	reached := false
	serveGuard = func(selftest.Guard) int { reached = true; return selftest.GuardOK }
	defer func() { serveGuard = old }()
	network := "chain_id=miner-bench\nnode=tcp://127.0.0.1:1\nrelay=http://127.0.0.1:1\n"
	for _, c := range []struct {
		name, settings, network string
		extra                   []string
	}{
		{"absent settings", "", "", nil},
		{"unknown key", "network=bench\nOLLAMA_MODEL=x\n", "", nil},
		{"absent network file", "network=bench\n", "", nil},
		{"models from the registry", "network=bench\n", network, nil},
		{"no identity name", "network=bench\nmodels=bench-model\n", network, nil},
		{"owner mode without an identity name", "network=bench\nmodels=bench-model\nowner=dendra1pyysjzgfpyysjzgfpyysjzgfpyysjzgf8u0rc0\n", network, nil},
		{"unsafe identity name", "network=bench\nmodels=bench-model\n", network, []string{"--id", "../x"}},
	} {
		_ = os.Remove(conf)
		_ = os.Remove(filepath.Join(networks, "bench.conf"))
		if c.settings != "" {
			write(conf, c.settings)
		}
		if c.network != "" {
			write(filepath.Join(networks, "bench.conf"), c.network)
			netsigtest.Sign(t, networks, "bench")
		}
		if got := runCLI(append(append([]string{}, args...), c.extra...)); got != exitRefused || reached {
			t.Fatalf("%s: exit %d (serve guard reached: %v), want %d before the guard", c.name, got, reached, exitRefused)
		}
	}
}

func TestStatusVerb(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	if got := statusCLI([]string{"--file", path, "--json"}); got != exitUnproven {
		t.Fatal("unread status is not unproven", got)
	}
	if got := statusCLI([]string{"--file", path, "--health"}); got != exitFailed {
		t.Fatal("unread status is healthy", got)
	}
	if got := statusCLI([]string{"--file", path}); got != exitRefused {
		t.Fatal("status without a mode accepted", got)
	}
	d, _ := status.NewBoard().Document([]supervise.State{{Name: "daemon", Core: true, Running: true}}, time.Now())
	if err := status.Write(path, d); err != nil {
		t.Fatal(err)
	}
	if got := statusCLI([]string{"--file", path, "--health"}); got != exitStopped {
		t.Fatal("fresh status is unhealthy", got)
	}
	if got := statusCLI([]string{"--file", path, "--json"}); got != exitStopped {
		t.Fatal("fresh status unreadable", got)
	}
}

// TestBootstrapWaitsForRegistration: no bootstrap deposit is owed before the registration, one is once registered,
// and none after a complete round.
func TestBootstrapWaitsForRegistration(t *testing.T) {
	b := status.NewBootstrapDeposits()
	now := time.Now()
	if bootstrapDue(false, b, now) {
		t.Fatal("a bootstrap round is owed before the registration")
	}
	if !bootstrapDue(true, b, now) {
		t.Fatal("no bootstrap round is owed once registered")
	}
	for _, k := range status.BootstrapKinds {
		if err := b.Record(k, "ok"); err != nil {
			t.Fatal(err)
		}
	}
	b.CloseRound(now)
	if bootstrapDue(true, b, now.Add(time.Hour)) {
		t.Fatal("a bootstrap round is owed after a complete one")
	}
}

// TestNotesKeepTheirNames: the seat's notes land in the judge block under the names the self-test reads.
func TestNotesKeepTheirNames(t *testing.T) {
	b := status.NewBoard()
	note := noteInto(b)
	for _, name := range []string{selftest.JudgeMemoryKey, selftest.JudgeDeclarationKey, "chain_epoch"} {
		note(name, map[string]any{"at": 1})
	}
	d, err := b.Document(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var judge, presence map[string]any
	if json.Unmarshal(d.Blocks["judge"], &judge) != nil || judge[selftest.JudgeMemoryKey] == nil || judge[selftest.JudgeDeclarationKey] == nil {
		t.Fatalf("judge block: %s", d.Blocks["judge"])
	}
	if json.Unmarshal(d.Blocks["presence"], &presence) != nil || presence["chain_epoch"] == nil {
		t.Fatalf("presence block: %s", d.Blocks["presence"])
	}
}

// TestRevealStateInTheDataVolume: `run` keeps the reveal state beside the state document, in the data volume
// (G127), one file per identity, never in /tmp nor in the keys directory.
func TestRevealStateInTheDataVolume(t *testing.T) {
	if got := revealStatePath(status.DefaultPath, "dm1abc"); got != "/data/state/reveal-dm1abc.json" {
		t.Fatal(got)
	}
	if got := revealStatePath("/srv/x/status.json", "dm1abc"); got != "/srv/x/reveal-dm1abc.json" {
		t.Fatal(got)
	}
}
