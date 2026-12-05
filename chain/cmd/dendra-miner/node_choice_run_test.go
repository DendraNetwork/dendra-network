package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/selftest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// run with local_node: its first call to the chain (the chain id it pins) goes to this machine's node when that node
// says it is synced, and to the network's node while it catches up; without local_node, to the network's node.
func TestRunUsesTheLocalNodeOnceSynced(t *testing.T) {
	for _, name := range []string{config.ChainIDEnv, config.NodeEnv, config.RelayEnv, config.CapacityURLEnv, config.ConfigURLEnv,
		config.HWReportURLEnv, chaincli.GasPriceEnv, "OLLAMA_ENDPOINT", "DENDRA_EMBED_MODE", "DENDRA_EMBED_API_MODEL", "OLLAMA_MODEL",
		"DENDRA_MODEL_ID", "DENDRA_JUDGE_ENDPOINT", "DENDRA_KEYRING_DIR", "DENDRA_MINER_PASSPHRASE"} {
		t.Setenv(name, "")
		_ = os.Unsetenv(name)
	}
	old := serveGuard
	serveGuard = func(selftest.Guard) int { return selftest.GuardOK }
	t.Cleanup(func() { serveGuard = old; chaincli.Choose(nil); chaincli.Use(nil) })

	catching := "false"
	localNode := "tcp://127.0.0.1:26657"
	oldStatus := localNodeStatus
	localNodeStatus = func(addr string) ([]byte, error) {
		if addr != localNode {
			return nil, fmt.Errorf("unreachable node %s", addr)
		}
		return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":"miner-bench"},"sync_info":{"latest_block_height":"77","latest_block_time":%q,"catching_up":%s}}}`,
			time.Now().UTC().Format(time.RFC3339Nano), catching)), nil
	}
	t.Cleanup(func() { localNodeStatus = oldStatus })
	remote := "https://api.example/rpc"

	dir := t.TempDir()
	networks, keys, bin := filepath.Join(dir, "networks"), filepath.Join(dir, "keys"), filepath.Join(dir, "bin")
	for _, d := range []string{networks, keys, bin} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(networks, "bench.conf"), []byte("chain_id=miner-bench\nnode="+remote+"\nrelay=https://relay.example\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	netsigtest.Sign(t, networks, "bench")
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(bin, "dendrad"), []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> '"+calls+"'\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	conf := filepath.Join(dir, "dendra-miner.conf")

	for _, c := range []struct {
		name, settings, catching, want string
	}{
		{"synced", "local_node=" + localNode + "\n", "false", "--node " + localNode},
		{"catching up", "local_node=" + localNode + "\n", "true", "--node " + remote},
		{"legacy loopback catching up", "node=" + localNode + "\n", "true", "--node " + remote},
		{"legacy loopback synced", "node=" + localNode + "\n", "false", "--node " + localNode},
		{"legacy loopback unreachable", "node=tcp://127.0.0.1:1\n", "false", "--node " + remote},
		{"no local node", "", "false", "--node " + remote},
	} {
		chaincli.Choose(nil)
		catching = c.catching
		_ = os.Remove(calls)
		if err := os.WriteFile(conf, []byte("network=bench\nmodels=bench-model\n"+c.settings), 0o600); err != nil {
			t.Fatal(err)
		}
		runCLI([]string{"--config", conf, "--networks", networks, "--keydir", keys, "--status", filepath.Join(dir, "status.json"), "--id", "bench-key"})
		b, err := os.ReadFile(calls)
		if err != nil {
			t.Fatalf("%s: no call to the chain: %v", c.name, err)
		}
		first := strings.SplitN(string(b), "\n", 2)[0]
		if !strings.HasPrefix(first, "status ") || !strings.Contains(first+" ", c.want+" ") {
			t.Fatalf("%s: the first call was %q, want %s", c.name, first, c.want)
		}
	}
}
