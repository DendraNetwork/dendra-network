package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

type selftestTransport func(*http.Request) (*http.Response, error)

func (f selftestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func captureMinerStdout(t *testing.T, run func([]string) int, args []string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stdout := os.Stdout
	os.Stdout = f
	defer func() { os.Stdout = stdout }()
	run(args)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInteractiveSelftestUsesDeclaredReference(t *testing.T) {
	transport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = transport })
	http.DefaultTransport = selftestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://node.invalid/status" {
			return nil, fmt.Errorf("unexpected selftest request to %s", r.URL)
		}
		body := `{"result":{"sync_info":{"catching_up":false,"latest_block_height":"100"}}}`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	pointVerbsAt(t, "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\n")
	if err := applyNetwork("selftest"); err != nil {
		t.Fatal(err)
	}
	out := captureMinerStdout(t, selftestCLI, []string{"--only", "C2", "--keydir", t.TempDir()})
	if !strings.Contains(out, "0 block(s) behind the network") {
		t.Fatalf("C2 did not measure lag: %s", out)
	}
}

func TestInteractiveSelftestUsesCapacityInventory(t *testing.T) {
	pointVerbsAt(t, "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\n")
	if err := applyNetwork("selftest"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, capacity.InventoryName), []byte(`{"gpu_count":1,"node_id":"inventory-miner"}`), 0600); err != nil {
		t.Fatal(err)
	}
	round := filepath.Join(dir, "round.json")
	now := time.Now().Unix()
	if err := os.WriteFile(round, []byte(fmt.Sprintf(`{"outcome":"sent","at":%d,"proven":true,"sent_at":%d}`, now, now)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(capacity.StatusFileEnv, round)
	t.Setenv("DENDRA_SIGN_KEY", "other-name")
	out := captureMinerStdout(t, selftestCLI, []string{"--only", "C8", "--keydir", dir})
	if !strings.Contains(out, "inventory-miner: fresh") {
		t.Fatalf("C8 did not use the installed inventory: %s", out)
	}
}

func TestStatusShowsDiskFallbackAndCardLabel(t *testing.T) {
	t.Setenv("DENDRA_NODE_DISK_FREE_GIB", "32")
	t.Setenv("DENDRA_NODE_DISK_NEED_GIB", "52")
	t.Setenv("DENDRA_CARD_LABEL", "g0")
	out := captureMinerStdout(t, statusCLI, []string{"--file", filepath.Join(t.TempDir(), "unread.json")})
	for _, word := range []string{"g0", "32 GiB free", "52 GiB needed", "run the installer again"} {
		if !strings.Contains(out, word) {
			t.Errorf("status misses %q: %s", word, out)
		}
	}
}

// pointVerbsAt makes applyNetwork read a fabricated settings file and declaration.
func pointVerbsAt(t *testing.T, declaration string) {
	t.Helper()
	dir := t.TempDir()
	nets := filepath.Join(dir, "networks")
	if err := os.MkdirAll(nets, 0o755); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(dir, "dendra-miner.conf")
	if err := os.WriteFile(conf, []byte("network=net9\nmodels=m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nets, "net9.conf"), []byte(declaration), 0o644); err != nil {
		t.Fatal(err)
	}
	netsigtest.Sign(t, nets, "net9")
	oldConf, oldNets := settingsForVerbs, networksForVerbs
	settingsForVerbs, networksForVerbs = conf, nets
	t.Cleanup(func() {
		settingsForVerbs, networksForVerbs = oldConf, oldNets
		verbSettings, verbNodes, verbDeclaration = nil, nil, nil
		chaincli.Choose(nil)
	})
	for _, k := range []string{config.ChainIDEnv, config.NodeEnv, config.RelayEnv, config.CapacityURLEnv, config.ConfigURLEnv} {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

// The verbs a host reader runs by `docker exec` (keys, selftest, judge, reveal) sign for and check the
// declared chain, read from the settings file: before G3 they read DENDRA_CHAIN_ID alone, which the image
// never sets, so `keys provision` refused and the self-test reported an empty relay.
func TestVerbsOutsideRunTakeTheDeclaredNetwork(t *testing.T) {
	pointVerbsAt(t, "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\n")
	for _, verb := range []string{"keys", "selftest", "judge", "reveal", "capacity", "presence", ""} {
		for _, k := range []string{config.ChainIDEnv, config.NodeEnv, config.RelayEnv} {
			_ = os.Unsetenv(k)
		}
		if err := applyNetwork(verb); err != nil {
			t.Fatalf("%q: %v", verb, err)
		}
		if got := os.Getenv(config.ChainIDEnv); got != "dendra-9" {
			t.Fatalf("%q: %s = %q, want the declared chain id", verb, config.ChainIDEnv, got)
		}
		if got := os.Getenv(config.RelayEnv); got != "https://relay.invalid" {
			t.Fatalf("%q: %s = %q, want the declared relay", verb, config.RelayEnv, got)
		}
		if got := os.Getenv(config.NodeEnv); got != "https://node.invalid" {
			t.Fatalf("%q: %s = %q, want the declared node", verb, config.NodeEnv, got)
		}
	}
}

// run resolves its own network from its flags, status reads the state document only, and probe runs in the
// hw-reader container without settings: none of them reads the declaration here.
func TestVerbsWithoutNetworkReadNoDeclaration(t *testing.T) {
	pointVerbsAt(t, "chain_id=\n")
	for _, verb := range []string{"run", "status", "probe"} {
		if err := applyNetwork(verb); err != nil {
			t.Fatalf("%q read the (undeclared) network: %v", verb, err)
		}
		if got := os.Getenv(config.ChainIDEnv); got != "" {
			t.Fatalf("%q set %s = %q", verb, config.ChainIDEnv, got)
		}
	}
	if err := applyNetwork("keys"); err == nil {
		t.Fatal("keys accepted an undeclared network")
	}
}

// A chain id the environment names otherwise is a refusal of the verb.
func TestVerbsRefuseAnotherChainIDInTheEnvironment(t *testing.T) {
	pointVerbsAt(t, "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\n")
	t.Setenv(config.ChainIDEnv, "dendra-testnet")
	if err := applyNetwork("keys"); err == nil {
		t.Fatal("keys accepted DENDRA_CHAIN_ID=dendra-testnet on a machine declared for dendra-9")
	}
}

// run's legacy environment carries the declared relay, which the self-test's relay checks read
// (internal/selftest/checks_relay.go, C5): before G3 run set the chain id and the node, not the relay.
func TestRunEnvironmentCarriesTheRelay(t *testing.T) {
	s, err := config.Parse("x.conf", []byte("network=net9\nmodels=m\n"))
	if err != nil {
		t.Fatal(err)
	}
	env := legacyEnv(s, &config.Network{Name: "net9", ChainID: "dendra-9", Node: "tcp://n.invalid:26657", Relay: "https://r.invalid",
		ConfigURL: "https://c.invalid/network-info.txt"})
	if env[config.RelayEnv] != "https://r.invalid" || env[config.ChainIDEnv] != "dendra-9" || env[config.ConfigURLEnv] == "" {
		t.Fatalf("legacy environment: %v", env)
	}
}

func TestReportVerbsRequireDeclaredDestinations(t *testing.T) {
	pointVerbsAt(t, "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid\n")
	dir := t.TempDir()
	t.Setenv("DENDRA_HW_STATUS_FILE", filepath.Join(dir, "hw.json"))
	t.Setenv("DENDRA_CAPACITY_STATUS_FILE", filepath.Join(dir, "cap.json"))
	if err := os.Remove(settingsForVerbs); err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"capacity", "hwsend"} {
		t.Setenv(config.HWReportURLEnv, "https://stale.invalid")
		if err := applyNetwork(verb); err != nil {
			continue
		}
		rc, diagnostic := captureMinerCommand(t, verbs[verb], []string{"--id", "dm1bench", "--keydir", t.TempDir(), "--once"})
		if rc != exitRefused || !strings.Contains(diagnostic, "signed network") {
			t.Errorf("%s attempted a round without a signed network (%d)", verb, rc)
		}
	}
}

func TestCapacityFallbackUsesDeclaredNode(t *testing.T) {
	pointVerbsAt(t, "chain_id=dendra-9\nnode=https://signed.invalid:26657/rpc\nrelay=https://relay.invalid\n")
	t.Setenv(config.NodeEnv, "https://custom.invalid")
	if err := applyNetwork("capacity"); err != nil {
		t.Fatal(err)
	}
	got, _ := capacity.RegistryURL(environment())
	if got != "https://signed.invalid/capacity" {
		t.Errorf("standalone capacity target %s", got)
	}
	s := &config.Settings{Node: "https://custom.invalid"}
	e := legacyEnv(s, &config.Network{Node: "https://signed.invalid"})
	got, _ = capacity.RegistryURL(e)
	if got != "https://signed.invalid/capacity" {
		t.Errorf("daemon capacity target %s", got)
	}
}
