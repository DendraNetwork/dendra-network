package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// local_node names this machine's node: absent by default, a loopback address with a port only, tcp or http.
func TestSettingsLocalNode(t *testing.T) {
	s, err := Parse("dendra-miner.conf", nil)
	if err != nil || s.LocalNode != "" {
		t.Fatalf("default local_node %q (%v)", s.LocalNode, err)
	}
	for _, good := range []string{"tcp://127.0.0.1:26657", "http://localhost:26657", "tcp://[::1]:26657", "tcp://127.0.0.1:26657/"} {
		s, err := Parse("dendra-miner.conf", []byte("local_node="+good+"\n"))
		if err != nil || s.LocalNode != good {
			t.Fatalf("%q: %q (%v)", good, s.LocalNode, err)
		}
		seen := map[string]string{}
		for _, e := range s.Effective() {
			seen[e.Key] = e.Source + "|" + e.Value
		}
		if seen["local_node"] != "file|"+good {
			t.Fatalf("%q: effective %q", good, seen["local_node"])
		}
	}
	for _, bad := range []string{
		"local_node=tcp://node:26657\n",                                        // a service name goes to a resolver
		"local_node=tcp://" + testaddr.Host("192.168.1.0/24", 10) + ":26657\n", // a private address is a path, not this machine
		"local_node=https://127.0.0.1:26657\n",                                 // no certificate names the loopback
		"local_node=tcp://127.0.0.1\n",                                         // no port
		"local_node=tcp://127.0.0.1:0\n",                                       // port out of range
		"local_node=tcp://127.0.0.1:65536\n",                                   // port out of range
		"local_node=tcp://127.0.0.1:26657/rpc\n",                               // a path
		"local_node=tcp://127.0.0.1:26657?x=1\n",                               // a query
		"local_node=tcp://u@127.0.0.1:26657\n",                                 // a user
		"local_node=127.0.0.1:26657\n",                                         // no scheme
		"local_node=tcp://127.0.0.1:026657\n",                                  // a port with a leading zero
	} {
		refusal(t, bad, "local_node")
	}
}

// The network file may declare the genesis of its nodes (https, with its sha256, together or not at all) and their
// seeds; a file without them still reads.
func TestNetworkFileGenesisAndSeeds(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, "mainnet.conf"), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, dir, "mainnet")
	}
	base := "chain_id=dendra-mainnet-1\nnode=https://api.example/rpc\nrelay=https://relay.example\n"
	write(base)
	n, err := LoadNetwork(dir, "mainnet")
	if err != nil || n.GenesisURL != "" || n.GenesisSHA256 != "" || n.Seeds != nil {
		t.Fatal(n, err)
	}
	sha := strings.Repeat("ab", 32)
	idA, idB := strings.Repeat("0a", 20), strings.Repeat("1b", 20)
	write(base + "genesis_url=https://api.example/genesis.json\ngenesis_sha256=" + sha + "\nseeds=" + idA + "@seed.example:26656, " + idB + "@203.0.113.7:26656\n")
	n, err = LoadNetwork(dir, "mainnet")
	if err != nil || n.GenesisURL != "https://api.example/genesis.json" || n.GenesisSHA256 != sha ||
		strings.Join(n.Seeds, "|") != idA+"@seed.example:26656|"+idB+"@203.0.113.7:26656" {
		t.Fatal(n, err)
	}
	for _, c := range []struct{ text, key string }{
		{"genesis_url=http://api.example/genesis.json\ngenesis_sha256=" + sha + "\n", "genesis_url"},
		{"genesis_url=http://127.0.0.1/genesis.json\ngenesis_sha256=" + sha + "\n", "genesis_url"},
		{"genesis_url=https://api.example/genesis.json\n", "genesis_sha256"},
		{"genesis_sha256=" + sha + "\n", "genesis_url"},
		{"genesis_url=https://api.example/genesis.json\ngenesis_sha256=" + strings.ToUpper(sha) + "\n", "genesis_sha256"},
		{"genesis_url=https://api.example/genesis.json\ngenesis_sha256=" + sha[:63] + "\n", "genesis_sha256"},
		{"seeds=" + idA + "\n", "seeds"},
		{"seeds=" + idA + "@seed.example\n", "seeds"},
		{"seeds=" + idA + "@seed.example:0\n", "seeds"},
		{"seeds=" + idA + "@seed.example:1023\n", "seeds"},
		{"seeds=" + idA + "@seed.example:70000\n", "seeds"},
		{"seeds=" + strings.ToUpper(idA) + "@seed.example:26656\n", "seeds"},
		{"seeds=" + idA + "@seed.example:26656,\n", "seeds"},
		{"seeds=" + idA + "@seed.example:26656," + idA + "@seed.example:26656\n", "seeds"},
		{"seeds=" + idA + "@seed.example:26656," + idA + "@alias.example:26656\n", "seeds"},
		{"seeds=" + idA + "@seed example:26656\n", "seeds"},
		{"seeds=" + idA + "@-seed.example:26656\n", "seeds"},
	} {
		write(base + c.text)
		_, err := LoadNetwork(dir, "mainnet")
		e, ok := err.(*Error)
		if !ok || e.Key != c.key {
			t.Fatalf("%q: %v, want a refusal of %s", c.text, err, c.key)
		}
	}
	var many []string
	for i := 0; i <= MaxSeeds; i++ {
		many = append(many, strings.Repeat("0", 38)+string(rune('a'+i/10))+string(rune('0'+i%10))+"@seed.example:26656")
	}
	write(base + "seeds=" + strings.Join(many, ",") + "\n")
	if _, err := LoadNetwork(dir, "mainnet"); err == nil {
		t.Fatalf("accepted %d seeds", len(many))
	}
	write(base + "seeds=" + strings.Join(many[:MaxSeeds], ",") + "\n")
	if n, err := LoadNetwork(dir, "mainnet"); err != nil || len(n.Seeds) != MaxSeeds {
		t.Fatalf("refused %d seeds: %v", MaxSeeds, err)
	}
}

func TestSignedPeerDirectorySettings(t *testing.T) {
	dir := t.TempDir()
	peer := strings.Repeat("a", 40) + "@[2001:db8::1]:28000"
	data := "chain_id=dendra\nnode=https://rpc.example\nrelay=https://relay.example\npersistent_peers=" + peer + "\np2p_witnesses=https://observer.example/mesh#" + strings.Repeat("ab", 32) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "mainnet.conf"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	netsigtest.Sign(t, dir, "mainnet")
	if _, err := LoadNetwork(dir, "mainnet"); err != nil {
		t.Fatal(err)
	}
}

func TestWitnessesNeedDistinctKeys(t *testing.T) {
	key := strings.Repeat("a", 64)
	dir := t.TempDir()
	data := "chain_id=dendra\nnode=https://rpc.example\nrelay=https://relay.example\np2p_witnesses=https://one.example/mesh#" + key + ",https://two.example/mesh#" + key + "\n"
	if err := os.WriteFile(filepath.Join(dir, "mainnet.conf"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	netsigtest.Sign(t, dir, "mainnet")
	if _, err := LoadNetwork(dir, "mainnet"); err == nil {
		t.Fatal("one witness counted twice")
	}
}
