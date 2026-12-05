package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// G76 (audit M2): every network address the kit reads (the node, the relay, the capacity and hardware
// registries) goes over TLS unless it names this machine or a service of the kit's own network
// (wire.CheckTransport). The declaration, the settings file's node= line, and the values the environment
// still carries are all held to it; the engines and alert_url are not network addresses and keep their rule.
const tlsDecl = "chain_id=dendra-9\nnode=https://rpc.example.invalid\nrelay=https://relay.example.invalid\n"

func TestNetworkFileHoldsEveryAddressToTheTransportRule(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, "net9.conf"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, dir, "net9")
	}
	for _, good := range []string{
		tlsDecl,
		"chain_id=dendra-9\nnode=tcp://127.0.0.1:26657\nrelay=http://127.0.0.1:8080\ncapacity_url=http://127.0.0.1:9/c\nhw_report_url=https://hw.example.invalid\n",
		"chain_id=dendra-9\nnode=https://rpc.example.invalid/rpc\nrelay=https://relay.example.invalid/\ncapacity_url=https://cap.example.invalid\n",
	} {
		write(good)
		if _, err := LoadNetwork(dir, "net9"); err != nil {
			t.Fatalf("%q: %v, want accepted", good, err)
		}
	}
	for key, line := range map[string]string{
		"node":          "chain_id=dendra-9\nnode=tcp://203.0.113.7:26657\nrelay=https://relay.example.invalid\n",
		"relay":         "chain_id=dendra-9\nnode=https://rpc.example.invalid\nrelay=http://relay.example.invalid\n",
		"capacity_url":  tlsDecl + "capacity_url=http://" + testaddr.Host("192.168.1.0/24", 20) + ":9/capacity\n",
		"hw_report_url": tlsDecl + "hw_report_url=http://hw.example.invalid\n",
	} {
		write(line)
		_, err := LoadNetwork(dir, "net9")
		var e *Error
		if !errors.As(err, &e) || e.Key != key || !errors.Is(err, wire.ErrClearRemote) {
			t.Fatalf("%s unencrypted to a remote host: %v, want a refusal naming %s", key, err, key)
		}
	}
}

func TestSettingsNodeHeldToTheTransportRule(t *testing.T) {
	for _, good := range []string{"node=https://rpc.example.invalid\n", "node=tcp://127.0.0.1:26657\n", "node=http://localhost:26657\n"} {
		if _, err := Parse("s.conf", []byte(good)); err != nil {
			t.Fatalf("%q: %v", good, err)
		}
	}
	// dendra-node is not a service of the mainnet kit (second review K1): it goes to the resolver like any name.
	if _, err := Parse("s.conf", []byte("node=tcp://dendra-node:26657\n")); !errors.Is(err, wire.ErrClearRemote) {
		t.Fatalf("node=tcp://dendra-node:26657: %v, want ErrClearRemote", err)
	}
	_, err := Parse("s.conf", []byte("node=tcp://"+testaddr.Host("10.1.2.0/24", 3)+":26657\n"))
	var e *Error
	if !errors.As(err, &e) || e.Key != "node" || e.Line != 1 || !errors.Is(err, wire.ErrClearRemote) {
		t.Fatalf("a private address, unencrypted: %v, want a refusal naming node at line 1", err)
	}
	// The engines and the alert address are not network addresses: a card on the LAN stays allowed.
	if _, err := Parse("s.conf", []byte("engine=http://"+testaddr.Host("192.168.1.0/24", 50)+":11434\nalert_url=http://alerts.example.invalid\n")); err != nil {
		t.Fatalf("an engine on the LAN: %v, want accepted", err)
	}
}

// The values the environment carries (a bench's doubles, an operator's override) are held to the same rule
// once a settings file declares the network: a clear relay in DENDRA_RELAY would carry the relay token.
func TestNetworkEnvHoldsTheEnvironmentToTheTransportRule(t *testing.T) {
	conf, nets := fabricated(t, "network=net9\nmodels=m\n", "net9", tlsDecl)
	if _, err := NetworkEnv(conf, nets, envOf(map[string]string{RelayEnv: "http://127.0.0.1:8080", NodeEnv: "tcp://localhost:26657"})); err != nil {
		t.Fatalf("local doubles in the environment: %v", err)
	}
	for _, name := range []string{NodeEnv, RelayEnv} {
		_, err := NetworkEnv(conf, nets, envOf(map[string]string{name: "http://remote.example.invalid:1"}))
		if !errors.Is(err, wire.ErrClearRemote) || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s unencrypted to a remote host: %v, want a refusal naming it", name, err)
		}
	}
	// The report destinations are never taken from the environment: a clear remote address there is replaced
	// by the declared one (or cleared), so nothing is ever sent to it.
	for _, name := range []string{CapacityURLEnv, HWReportURLEnv} {
		got, err := NetworkEnv(conf, nets, envOf(map[string]string{name: "http://remote.example.invalid:1"}))
		if v, set := got[name]; err != nil || !set || v == "http://remote.example.invalid:1" {
			t.Fatalf("%s from the environment survived: %v, %v", name, got, err)
		}
	}
	// The node the capacity registry is derived from (capacity.RegistryURL), as the equivalence bench s4 gave it
	// before G76: a clear tcp node that is not local is refused before any verb reads it.
	_, err := NetworkEnv(conf, nets, envOf(map[string]string{NodeEnv: "tcp://rpc.bench.example:26657"}))
	if !errors.Is(err, wire.ErrClearRemote) || !strings.Contains(err.Error(), NodeEnv) {
		t.Fatalf("a clear tcp node to a remote host: %v, want a refusal naming %s", err, NodeEnv)
	}
	conf, nets = fabricated(t, "network=net9\nmodels=m\nnode=https://own.example.invalid\n", "net9", tlsDecl)
	got, err := NetworkEnv(conf, nets, envOf(nil))
	if err != nil || got[NodeEnv] != "https://own.example.invalid" {
		t.Fatalf("the settings file's node over TLS: %v, %v", got, err)
	}
}
