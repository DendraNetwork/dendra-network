package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// fabricated writes a settings file naming network and a declaration of it under networks/.
func fabricated(t *testing.T, settings, network, declaration string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	nets := filepath.Join(dir, "networks")
	if err := os.MkdirAll(nets, 0o755); err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(dir, "dendra-miner.conf")
	if err := os.WriteFile(conf, []byte(settings), 0o644); err != nil {
		t.Fatal(err)
	}
	if declaration != "" {
		if err := os.WriteFile(filepath.Join(nets, network+".conf"), []byte(declaration), 0o644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, nets, network)
	}
	return conf, nets
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

const declared = "chain_id=dendra-9\nnode=https://node.invalid\nrelay=https://relay.invalid/\ncapacity_url=https://cap.invalid\n"

func TestNetworkEnvWithoutSettingsKeepsTheEnvironment(t *testing.T) {
	got, err := NetworkEnv(filepath.Join(t.TempDir(), "absent.conf"), t.TempDir(), envOf(nil))
	if err != nil || got != nil {
		t.Fatalf("no settings file: got %v, %v; want nil, nil", got, err)
	}
}

func TestNetworkEnvReadsTheDeclaredNetwork(t *testing.T) {
	conf, nets := fabricated(t, "network=net9\nmodels=m\n", "net9", declared)
	got, err := NetworkEnv(conf, nets, envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{ChainIDEnv: "dendra-9", NodeEnv: "https://node.invalid", RelayEnv: "https://relay.invalid",
		CapacityURLEnv: "https://cap.invalid"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("%s = %q, want %q (all: %v)", k, got[k], v, got)
		}
	}
}

func TestNetworkEnvSettingsNodeWinsOverTheDeclaration(t *testing.T) {
	conf, nets := fabricated(t, "network=net9\nnode=https://own.invalid\n", "net9", declared)
	got, err := NetworkEnv(conf, nets, envOf(nil))
	if err != nil || got[NodeEnv] != "https://own.invalid" {
		t.Fatalf("node = %q, %v; want the settings file's node", got[NodeEnv], err)
	}
}

// The declaration pins the chain id: one the environment names otherwise is a refusal, not an override.
func TestNetworkEnvRefusesAnotherChainIDInTheEnvironment(t *testing.T) {
	conf, nets := fabricated(t, "network=net9\n", "net9", declared)
	_, err := NetworkEnv(conf, nets, envOf(map[string]string{ChainIDEnv: "dendra-testnet"}))
	var e *Error
	if !errors.As(err, &e) || e.Key != "network" || !strings.Contains(e.Why, "dendra-testnet") {
		t.Fatalf("got %v; want a refusal naming the environment's chain id", err)
	}
	got, err := NetworkEnv(conf, nets, envOf(map[string]string{ChainIDEnv: "dendra-9"}))
	if err != nil || got[ChainIDEnv] != "dendra-9" {
		t.Fatalf("the same chain id: got %v, %v", got, err)
	}
}

func TestNetworkEnvKeepsEndpointsAlreadySet(t *testing.T) {
	conf, nets := fabricated(t, "network=net9\n", "net9", declared)
	got, err := NetworkEnv(conf, nets, envOf(map[string]string{NodeEnv: "tcp://127.0.0.1:1", RelayEnv: "http://127.0.0.1:2"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got[NodeEnv]; ok {
		t.Fatalf("node overridden: %v", got)
	}
	if _, ok := got[RelayEnv]; ok {
		t.Fatalf("relay overridden: %v", got)
	}
	if got[ChainIDEnv] != "dendra-9" {
		t.Fatalf("chain id = %q", got[ChainIDEnv])
	}
}

// A network whose chain id is not filled in yet (the mainnet before its genesis) is refused, naming the key.
func TestNetworkEnvRefusesAnUndeclaredNetwork(t *testing.T) {
	conf, nets := fabricated(t, "network=mainnet\n", "mainnet", "# filled at genesis\nchain_id=\nnode=\nrelay=\n")
	_, err := NetworkEnv(conf, nets, envOf(nil))
	var e *Error
	if !errors.As(err, &e) || e.Key != "chain_id" {
		t.Fatalf("got %v; want a refusal naming chain_id", err)
	}
	conf, nets = fabricated(t, "network=net8\n", "net8", "")
	if _, err := NetworkEnv(conf, nets, envOf(nil)); err == nil || !strings.Contains(err.Error(), "network file unreadable") {
		t.Fatalf("no declaration: got %v", err)
	}
}

func TestNetworkEnvRefusesBrokenSettings(t *testing.T) {
	conf, nets := fabricated(t, "network=net9\nnetwork=net9\n", "net9", declared)
	if _, err := NetworkEnv(conf, nets, envOf(nil)); err == nil || !strings.Contains(err.Error(), "given twice") {
		t.Fatalf("got %v; want the settings refusal", err)
	}
}

func TestPresenceInheritsLegacyLoopback(t *testing.T) {
	const local = "tcp://127.0.0.1:26657"
	conf, nets := fabricated(t, "network=net9\nnode="+local+"\n", "net9", declared)
	r, err := ResolveVerbNetwork(conf, nets, envOf(map[string]string{NodeEnv: local}))
	if err != nil || r.Env[NodeEnv] != "https://node.invalid" || r.LocalNode != local {
		t.Fatalf("legacy presence routes: remote %q, local %q, %v", r.Env[NodeEnv], r.LocalNode, err)
	}
}
func TestStandaloneSignedReportDestinations(t *testing.T) {
	for _, hw := range []string{"", "https://hw.invalid"} {
		conf, nets := fabricated(t, "network=net9\n", "net9", declared+"hw_report_url="+hw+"\n")
		env := map[string]string{CapacityURLEnv: "https://stale.invalid", HWReportURLEnv: "https://stale.invalid"}
		r, err := ResolveVerbNetwork(conf, nets, envOf(env))
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range r.Env {
			env[k] = v
		}
		if env[CapacityURLEnv] != "https://cap.invalid" || env[HWReportURLEnv] != hw {
			t.Errorf("effective report destinations: %q, %q", env[CapacityURLEnv], env[HWReportURLEnv])
		}
	}
}
