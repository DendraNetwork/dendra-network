package main

import (
	"strings"
	"testing"
)

// fakeConfigTOML is the layout of the config.toml `dendrad init` writes (CometBFT v0.39.4, config/toml.go), the keys
// node-init writes and their neighbours: laddr in [rpc] and in [p2p], enable in [statesync] and in another section,
// commented lines that look like keys.
const fakeConfigTOML = `# This is a TOML config file.
proxy_app = "tcp://127.0.0.1:26658"
moniker = "dendra-kit"

[rpc]
# TCP or Unix socket address for the RPC server to listen on
laddr = "tcp://127.0.0.1:26657"
unsafe = true
# pprof listen address (https://golang.org/pkg/net/http/pprof)
pprof_laddr = "localhost:6060"

[p2p]
# Address to listen for incoming connections
laddr = "tcp://0.0.0.0:26656"
# external_address = "example"
external_address = ""
seeds = ""
persistent_peers = ""
pex = true
allow_duplicate_ip = false

[p2p.libp2p]
enabled = false

[statesync]
enable = false
rpc_servers = ""
trust_height = 0
trust_hash = ""
trust_period = "168h0m0s"
discovery_time = "15s"
temp_dir = ""

[instrumentation]
prometheus = false
`

// fakeAppTOML is the layout of the app.toml `dendrad init` writes (cosmos-sdk v0.54.4, server/config/toml.go).
const fakeAppTOML = `# This is a TOML config file.
minimum-gas-prices = ""
pruning = "default"
pruning-keep-recent = "0"
pruning-interval = "0"
halt-height = 0
min-retain-blocks = 0

[api]
enable = false
address = "tcp://localhost:1317"

[grpc]
enable = true
address = "localhost:9090"

[state-sync]
snapshot-interval = 0
snapshot-keep-recent = 2
`

func TestApplyTOMLWritesEachKeyInItsSection(t *testing.T) {
	out, changed, err := applyTOML("config.toml", []byte(fakeConfigTOML), []tomlSet{
		{"p2p", "laddr", `"tcp://0.0.0.0:26656"`},
		{"rpc", "laddr", `"tcp://127.0.0.1:26657"`},
		{"p2p", "external_address", `"203.0.113.9:26656"`},
		{"statesync", "enable", "true"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 2 || changed[0] != `[p2p] external_address: "" -> "203.0.113.9:26656"` || changed[1] != "[statesync] enable: false -> true" {
		t.Fatalf("changes: %q", changed)
	}
	want := strings.Replace(fakeConfigTOML, "external_address = \"\"", "external_address = \"203.0.113.9:26656\"", 1)
	want = strings.Replace(want, "[statesync]\nenable = false", "[statesync]\nenable = true", 1)
	if string(out) != want {
		t.Fatalf("content:\n%s", out)
	}
	if !strings.Contains(string(out), "[p2p.libp2p]\nenabled = false") || !strings.Contains(string(out), "# external_address = \"example\"") {
		t.Fatal("a neighbour line was changed")
	}
	same, none, err := applyTOML("config.toml", out, []tomlSet{{"p2p", "external_address", `"203.0.113.9:26656"`}})
	if err != nil || none != nil || string(same) != string(out) {
		t.Fatalf("an unchanged value was rewritten: %q %v", none, err)
	}
	app, changed, err := applyTOML("app.toml", []byte(fakeAppTOML), []tomlSet{{"", "min-retain-blocks", "241920"}, {"state-sync", "snapshot-interval", "500"}})
	if err != nil || len(changed) != 2 || !strings.Contains(string(app), "\nmin-retain-blocks = 241920\n") ||
		!strings.Contains(string(app), "[api]\nenable = false") || !strings.Contains(string(app), "snapshot-interval = 500") {
		t.Fatalf("app.toml: %q %v\n%s", changed, err, app)
	}
}

func TestApplyTOMLRefusesAnotherTemplate(t *testing.T) {
	for _, c := range []struct {
		name, content string
		set           tomlSet
	}{
		{"a key absent from its section", fakeConfigTOML, tomlSet{"p2p", "trust_height", "1"}},
		{"a section that does not exist", fakeConfigTOML, tomlSet{"consensus", "timeout_commit", `"5s"`}},
		{"a key only in a commented line", "[p2p]\n# seeds = \"\"\n", tomlSet{"p2p", "seeds", `""`}},
		{"a key written twice", "[p2p]\nseeds = \"\"\nseeds = \"x\"\n", tomlSet{"p2p", "seeds", `""`}},
		{"a key of an array of tables", "[[p2p]]\nseeds = \"\"\n", tomlSet{"p2p", "seeds", `""`}},
		{"a broken header", "[p2p]]\nseeds = \"\"\n", tomlSet{"p2p", "seeds", `""`}},
	} {
		if _, _, err := applyTOML("config.toml", []byte(c.content), []tomlSet{c.set}); err == nil {
			t.Errorf("%s: accepted", c.name)
		}
	}
}

func TestTOMLStringRefusesWhatNeedsAnEscape(t *testing.T) {
	for _, ok := range []string{"", "tcp://0.0.0.0:26656", "0a@example.com:26656,1b@203.0.113.7:26656", "/data/state/statesync-tmp", "0.0025udndr"} {
		if v, err := tomlString(ok); err != nil || v != `"`+ok+`"` {
			t.Fatalf("%q: %q %v", ok, v, err)
		}
	}
	for _, bad := range []string{`a"b`, `a\b`, "a\nb", "a b", "a#b", "caf" + string(rune(0xe9))} {
		if _, err := tomlString(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}
