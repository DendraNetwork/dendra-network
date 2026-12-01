package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// G102: run and the verbs a host reader execs sign for the network file the release key signed, and for no other.

// stderrOf runs f with os.Stderr captured.
func stderrOf(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() { b, _ := io.ReadAll(r); done <- string(b) }()
	f()
	os.Stderr = old
	_ = w.Close()
	return <-done
}

func TestRunRefusesAnUnsignedNetworkFile(t *testing.T) {
	dir := t.TempDir()
	networks, keys := filepath.Join(dir, "networks"), filepath.Join(dir, "keys")
	for _, d := range []string{networks, keys} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	conf := filepath.Join(dir, "dendra-miner.conf")
	if err := os.WriteFile(conf, []byte("network=bench\nmodels=bench-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	decl := filepath.Join(networks, "bench.conf")
	if err := os.WriteFile(decl, []byte("chain_id=miner-bench\nnode=tcp://127.0.0.1:1\nrelay=http://127.0.0.1:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	netsigtest.Sign(t, networks, "bench")
	// Changed after it was signed: the relay an attacker would point the miner at.
	if err := os.WriteFile(decl, []byte("chain_id=miner-bench\nnode=tcp://127.0.0.1:1\nrelay=http://127.0.0.1:2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := serveGuard
	reached := false
	serveGuard = func(selftest.Guard) int { reached = true; return selftest.GuardOK }
	defer func() { serveGuard = old }()
	var got int
	out := stderrOf(t, func() {
		got = runCLI([]string{"--config", conf, "--networks", networks, "--keydir", keys, "--status", filepath.Join(dir, "status.json"), "--id", "m-bench"})
	})
	if got != exitRefused || reached || !strings.Contains(out, "run refused: network") || !strings.Contains(out, "signature") {
		t.Fatalf("exit %d, serve guard reached %v, stderr %q; want a refusal of the network's signature", got, reached, out)
	}
}

func TestVerbsRefuseAnUnsignedDeclaration(t *testing.T) {
	pointVerbsAt(t, "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\n")
	if err := os.Remove(filepath.Join(networksForVerbs, "net9.conf.sig")); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"keys", "selftest", "judge", "reveal"} {
		if err := applyNetwork(verb); err == nil || !strings.Contains(err.Error(), "not signed") {
			t.Fatalf("%q: got %v, want a refusal of the unsigned declaration", verb, err)
		}
	}
}

// G107: the name the network's hardware registry travels under is the one the sender reads.
func TestHardwareRegistryTravelsUnderTheSendersName(t *testing.T) {
	if config.HWReportURLEnv != hwsend.ReportURLEnv {
		t.Fatalf("config sets %s, hwsend reads %s", config.HWReportURLEnv, hwsend.ReportURLEnv)
	}
}
