package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/testaddr"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/mesh"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

const (
	niChain   = "dendra-mainnet-1"
	niGenesis = `{"genesis_time":"2026-12-01T12:00:00Z","chain_id":"dendra-mainnet-1","initial_height":"1"}`
	niSrvA    = "https://rpc-a.example/rpc"
	niSrvB    = "https://rpc-b.example/rpc"
	niGenURL  = "https://api.example/genesis.json"
	niHashA   = "D4940B3688AEA5934A5BDEB8108620A2CF7D6F95470854CBDC32DA0E9A736926"
	niHashB   = "0D4940B3688AEA5934A5BDEB8108620A2CF7D6F95470854CBDC32DA0E9A73692"
	niSeedA   = "0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a@example.org:26656"
	niSeedB   = "1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b1b@203.0.113.7:26656"
)

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func niStatus(network string, height uint64) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":%q},"sync_info":{"latest_block_height":"%d","catching_up":false}}}`, network, height)
}

// niBlock carries the trap a reader by key falls into: a hash under last_block_id before the one under block_id.
func niBlock(height uint64, hash string) string {
	return fmt.Sprintf(`{"result":{"block":{"header":{"height":"%d","last_block_id":{"hash":"1111111111111111111111111111111111111111111111111111111111111111"}}},"block_id":{"hash":%q}}}`,
		height, strings.ToLower(hash))
}

// niWorld is one machine for node-init: its home, its network file, the servers it reaches (url -> answer) and the
// calls it made.
type niWorld struct {
	t       *testing.T
	home    string
	net     *config.Network
	env     map[string]string
	answers map[string]string
	gets    []string
	inits   int
	out     strings.Builder
}

func newNIWorld(t *testing.T) *niWorld {
	w := &niWorld{t: t, home: filepath.Join(t.TempDir(), "node"), env: map[string]string{}, answers: map[string]string{
		niSrvA + "/status":             niStatus(niChain, 50000),
		niSrvB + "/status":             niStatus(niChain, 50010),
		niSrvA + "/block?height=49000": niBlock(49000, niHashA),
		niSrvB + "/block?height=49000": niBlock(49000, niHashA),
		niGenURL:                       niGenesis,
	}}
	w.net = &config.Network{Name: "mainnet", ChainID: niChain, MinGasPrice: "0.0025udndr", GenesisURL: niGenURL,
		GenesisSHA256: sha(niGenesis), Seeds: []string{niSeedA, niSeedB}, StateSyncRPC: []string{niSrvA, niSrvB}}
	return w
}

func (w *niWorld) nodeHome() *nodeHome {
	return &nodeHome{home: w.home, network: w.net, getenv: func(k string) string { return w.env[k] },
		replayFloor: func() (uint64, error) { return 0, nil },
		out:         &w.out,
		get: func(url string, limit int64) ([]byte, error) {
			w.gets = append(w.gets, url)
			a, ok := w.answers[url]
			if !ok {
				return nil, errors.New("connection refused")
			}
			if int64(len(a)) > limit {
				return nil, errors.New("over its bound")
			}
			return []byte(a), nil
		},
		initHome: func(home, chainID string) error {
			w.inits++
			if chainID != w.net.ChainID {
				w.t.Fatalf("init for %q", chainID)
			}
			cfg := filepath.Join(home, "config")
			if err := os.MkdirAll(cfg, 0o700); err != nil {
				return err
			}
			for name, text := range map[string]string{"config.toml": fakeConfigTOML, "app.toml": fakeAppTOML,
				"genesis.json": `{"chain_id":"dendra-mainnet-1","app_state":{}}`, "node_key.json": `{"priv_key":"x"}`} {
				if err := os.WriteFile(filepath.Join(cfg, name), []byte(text), 0o600); err != nil {
					return err
				}
			}
			return nil
		}}
}

func (w *niWorld) run() error { return prepareNodeHome(w.nodeHome()) }

func (w *niWorld) read(name string) string {
	b, err := os.ReadFile(filepath.Join(w.home, "config", name))
	if err != nil {
		return ""
	}
	return string(b)
}

func (w *niWorld) mtime(name string) time.Time {
	fi, err := os.Stat(filepath.Join(w.home, "config", name))
	if err != nil {
		w.t.Fatal(err)
	}
	return fi.ModTime()
}

func has(t *testing.T, text string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains("\n"+text, "\n"+l+"\n") {
			t.Fatalf("no line %q in:\n%s", l, text)
		}
	}
}

// Two weeks of blocks at 5 s is 241920 (R274 a): the figure the brief gives, held to the constant.
func TestNodeKeptBlocksIsTwoWeeks(t *testing.T) {
	if nodeKeptBlocks != 241920 || nodeSnapshotInterval*2 != nodeTrustLag {
		t.Fatalf("kept %d, snapshots every %d for a lag of %d", nodeKeptBlocks, nodeSnapshotInterval, nodeTrustLag)
	}
}

func TestNodeInitPreparesAFreshHome(t *testing.T) {
	w := newNIWorld(t)
	w.env["DENDRA_EXTERNAL_ADDRESS"] = "198.51.100.4:26656"
	if err := w.run(); err != nil {
		t.Fatal(err, w.out.String())
	}
	if w.inits != 1 || w.read("genesis.json") != niGenesis {
		t.Fatalf("init %d, genesis %q", w.inits, w.read("genesis.json"))
	}
	has(t, w.read("config.toml"),
		`seeds = "`+niSeedA+","+niSeedB+`"`,
		`external_address = ""`,
		`allow_duplicate_ip = false`,
		`persistent_peers = "`+niSeedA+","+niSeedB+`"`,
		`laddr = "tcp://127.0.0.1:26657"`,
		`unsafe = false`,
		`pprof_laddr = ""`,
		`laddr = "tcp://0.0.0.0:26656"`,
		"[statesync]\nenable = true",
		`rpc_servers = "`+niSrvA+","+niSrvB+`"`,
		// The lowest head (50000) less the lag; the hash of block_id, not of last_block_id.
		`trust_height = 49000`,
		`trust_hash = "`+niHashA+`"`,
		`temp_dir = "`+filepath.Join(w.home, "statesync-tmp")+`"`)
	has(t, w.read("app.toml"),
		`address = "tcp://127.0.0.1:1317"`,
		`minimum-gas-prices = "0.0025udndr"`,
		`pruning = "custom"`,
		`pruning-keep-recent = "241920"`,
		`pruning-interval = "10"`,
		`min-retain-blocks = 241920`,
		`snapshot-interval = 500`,
		`snapshot-keep-recent = 2`,
		"[api]\nenable = true")
	rec := w.read(nodeRecordName)
	if !strings.Contains(rec, `"arrival": "state sync"`) || !strings.Contains(rec, `"trust_height": 49000`) || !strings.Contains(rec, sha(niGenesis)) {
		t.Fatalf("record:\n%s", rec)
	}
	if fi, err := os.Stat(filepath.Join(w.home, "statesync-tmp")); err != nil || !fi.IsDir() {
		t.Fatal("no directory for the snapshot chunks", err)
	}
}

// A second run on a prepared home asks no server, writes no file, and a change of the settings changes its lines only.
func TestNodeInitRerunChangesOnlyWhatTheSettingsChanged(t *testing.T) {
	w := newNIWorld(t)
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	files := []string{"config.toml", "app.toml", "genesis.json", nodeRecordName}
	before, at := map[string]string{}, map[string]time.Time{}
	for _, f := range files {
		before[f], at[f] = w.read(f), w.mtime(f)
	}
	gets := len(w.gets)
	time.Sleep(20 * time.Millisecond)
	w.answers = map[string]string{} // every server is gone: a prepared home needs none
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	if len(w.gets) != gets || w.inits != 1 {
		t.Fatalf("a rerun asked %v, init %d", w.gets[gets:], w.inits)
	}
	for _, f := range files {
		if w.read(f) != before[f] || !w.mtime(f).Equal(at[f]) {
			t.Fatalf("a rerun rewrote %s", f)
		}
	}
	// The settings change: a public address, and the Windows forward in nat mode.
	w.env["DENDRA_EXTERNAL_ADDRESS"] = "198.51.100.4:26656"
	w.env["DENDRA_WINDOWS_PORT_FORWARD"] = "nat"
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if w.read(f) != before[f] {
			t.Fatalf("unverified candidate changed %s", f)
		}
	}
}

// The trust point: three answers, never two. Nothing is written unless it is agreed or there is none to take.
func TestNodeInitTrustPoint(t *testing.T) {
	for _, c := range []struct {
		name      string
		edit      func(w *niWorld)
		transient bool
		refused   bool
		enable    string
	}{
		{"the servers disagree", func(w *niWorld) { w.answers[niSrvB+"/block?height=49000"] = niBlock(49000, niHashB) }, false, true, ""},
		{"a server of another network", func(w *niWorld) { w.answers[niSrvB+"/status"] = niStatus("dendra-testnet", 50010) }, false, true, ""},
		{"a server that does not answer", func(w *niWorld) { delete(w.answers, niSrvB+"/status") }, true, false, ""},
		{"a block without block_id", func(w *niWorld) {
			w.answers[niSrvA+"/block?height=49000"] = strings.Replace(niBlock(49000, niHashA), `,"block_id":{"hash":"`+strings.ToLower(niHashA)+`"}`, "", 1)
		}, true, false, ""},
		{"another block than the one asked", func(w *niWorld) { w.answers[niSrvA+"/block?height=49000"] = niBlock(48999, niHashA) }, true, false, ""},
		{"a status without a height", func(w *niWorld) {
			w.answers[niSrvA+"/status"] = `{"result":{"node_info":{"network":"` + niChain + `"},"sync_info":{"catching_up":false}}}`
		}, true, false, ""},
		{"a server that is not https", func(w *niWorld) { w.net.StateSyncRPC = []string{"http://127.0.0.1:26657"} }, false, true, ""},
		{"a young chain", func(w *niWorld) {
			w.answers[niSrvA+"/status"], w.answers[niSrvB+"/status"] = niStatus(niChain, 900), niStatus(niChain, 1000)
		}, false, false, "false"},
		// A server at height zero holds no block yet: asked again at the next start, never a replay recorded for good.
		{"a server without a block yet", func(w *niWorld) { w.answers[niSrvA+"/status"] = niStatus(niChain, 0) }, true, false, ""},
		{"no server with a block yet", func(w *niWorld) {
			w.answers[niSrvA+"/status"], w.answers[niSrvB+"/status"] = niStatus(niChain, 0), niStatus(niChain, 0)
		}, true, false, ""},
		{"no server named", func(w *niWorld) { w.net.StateSyncRPC = nil }, false, false, "false"},
		{"one server, named twice", func(w *niWorld) { w.net.StateSyncRPC = []string{niSrvA, niSrvA + "/"} }, false, false, "false"},
		// Two paths, two ports, two cases of one host are one witness: no trust point, whatever they serve.
		{"one host, two paths", func(w *niWorld) {
			w.net.StateSyncRPC = []string{niSrvA, "https://RPC-A.example:443/other"}
			w.answers["https://RPC-A.example:443/other/status"] = niStatus(niChain, 50000)
			w.answers["https://RPC-A.example:443/other/block?height=49000"] = niBlock(49000, niHashA)
		}, false, false, "false"},
		{"one server, not https, beside another", func(w *niWorld) {
			w.net.StateSyncRPC = []string{niSrvA, "http://rpc-b.example/rpc"}
		}, false, true, ""},
	} {
		w := newNIWorld(t)
		c.edit(w)
		err := w.run()
		switch {
		case c.transient || c.refused:
			if err == nil || errors.Is(err, errTransient) != c.transient {
				t.Fatalf("%s: %v, want transient %v", c.name, err, c.transient)
			}
			if w.inits != 0 || w.read("genesis.json") != "" || w.read(nodeRecordName) != "" {
				t.Fatalf("%s: the home was written", c.name)
			}
		default:
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			has(t, w.read("config.toml"), "[statesync]\nenable = "+c.enable)
		}
	}
	// One server is one host's word: the node replays from the genesis, asks that server nothing, and says why.
	w := newNIWorld(t)
	w.net.StateSyncRPC = []string{niSrvA}
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.read(nodeRecordName), `"arrival": "replay from the genesis"`) || strings.Contains(w.read("config.toml"), "trust_height = 4") ||
		strings.Contains(w.read("config.toml"), "rpc_servers = \"https") {
		t.Fatalf("one server gave a trust point:\n%s", w.read("config.toml"))
	}
	for _, g := range w.gets {
		if strings.HasPrefix(g, niSrvA) {
			t.Fatalf("one server was asked %s", g)
		}
	}
	if !strings.Contains(w.out.String(), "needs two that agree") {
		t.Fatalf("one server was not said:\n%s", w.out.String())
	}
	w = newNIWorld(t)
	w.net.StateSyncRPC = nil
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.read(nodeRecordName), `"arrival": "replay from the genesis"`) || strings.Contains(w.read("config.toml"), "trust_height = 4") {
		t.Fatalf("a replay wrote a trust point:\n%s", w.read("config.toml"))
	}
}

// The genesis is the one the network file's digest names, for its chain, or nothing is installed; a prepared home of
// another genesis, or whose genesis changed, is never rewritten.
func TestNodeInitGenesis(t *testing.T) {
	w := newNIWorld(t)
	w.answers[niGenURL] = strings.Replace(niGenesis, "12:00:00", "12:00:01", 1)
	if err := w.run(); err == nil || errors.Is(err, errTransient) || w.read("genesis.json") != "" || w.inits != 0 {
		t.Fatalf("a genesis of another digest: %v", err)
	}
	w = newNIWorld(t)
	other := strings.Replace(niGenesis, niChain, "dendra-mainnet-2", 1)
	w.answers[niGenURL], w.net.GenesisSHA256 = other, sha(other)
	if err := w.run(); err == nil || !strings.Contains(err.Error(), "dendra-mainnet-2") || w.read(nodeRecordName) != "" {
		t.Fatalf("a genesis of another chain: %v", err)
	}
	w = newNIWorld(t)
	delete(w.answers, niGenURL)
	if err := w.run(); !errors.Is(err, errTransient) || w.read(nodeRecordName) != "" {
		t.Fatalf("an unreachable genesis: %v", err)
	}

	w = newNIWorld(t)
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	config := w.read("config.toml")
	w.net.GenesisSHA256 = sha("another genesis")
	if err := w.run(); err == nil || !strings.Contains(err.Error(), "new volume") || w.read("config.toml") != config {
		t.Fatalf("the network file names another genesis: %v", err)
	}
	w.net.GenesisSHA256 = sha(niGenesis)
	if err := os.WriteFile(filepath.Join(w.home, "config", "genesis.json"), []byte(niGenesis+" "), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.run(); err == nil || w.read("genesis.json") != niGenesis+" " {
		t.Fatalf("a home whose genesis changed: %v", err)
	}

	w = newNIWorld(t)
	if err := os.MkdirAll(filepath.Join(w.home, "data", "blockstore.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := w.run(); err == nil || len(w.gets) != 0 {
		t.Fatalf("a home with blocks and no record: %v, asked %v", err, w.gets)
	}
	w = newNIWorld(t)
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.home, "config", nodeRecordName), []byte(`{"chain_id":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.run(); err == nil {
		t.Fatal("a record that does not read was taken")
	}
}

// Review A F5: a record is read again at every start, and every guard of its trust point refuses a record that breaks
// it, the home unchanged; the same record untouched is taken.
func TestNodeInitRecordGuards(t *testing.T) {
	for _, c := range []struct{ name, old, new string }{
		{"unchanged", "", ""},
		{"a trust height of zero", `"trust_height": 49000`, `"trust_height": 0`},
		{"a trust hash in lower case", `"trust_hash": "` + niHashA + `"`, `"trust_hash": "` + strings.ToLower(niHashA) + `"`},
		{"a server that is not https", `"` + niSrvB + `"`, `"http://rpc-b.example/rpc"`},
		{"servers on one host", `"` + niSrvB + `"`, `"https://rpc-a.example/other"`},
		{"no server", `"` + niSrvA + `",`, ``},
	} {
		w := newNIWorld(t)
		if err := w.run(); err != nil {
			t.Fatal(err)
		}
		rec := w.read(nodeRecordName)
		if c.old != "" {
			if !strings.Contains(rec, c.old) {
				t.Fatalf("%s: %q is not in the record:\n%s", c.name, c.old, rec)
			}
			rec = strings.Replace(rec, c.old, c.new, 1)
			if err := os.WriteFile(filepath.Join(w.home, "config", nodeRecordName), []byte(rec), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		config := w.read("config.toml")
		err := w.run()
		if (err == nil) != (c.old == "") || w.read("config.toml") != config {
			t.Fatalf("%s: %v", c.name, err)
		}
	}
}

// Review A F5: a block hash that is not 64 hexadecimal digits is no trust point, even when every server serves it.
func TestNodeInitTrustHashIsRead(t *testing.T) {
	w := newNIWorld(t)
	bad := niBlock(49000, strings.Repeat("Z", 64))
	w.answers[niSrvA+"/block?height=49000"], w.answers[niSrvB+"/block?height=49000"] = bad, bad
	if err := w.run(); !errors.Is(err, errTransient) || w.read(nodeRecordName) != "" {
		t.Fatalf("a hash that is not one: %v", err)
	}
}

// A network file that does not say how a node starts is refused before anything is asked or written.
func TestNodeInitRefusesAnUndeclaredNode(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(w *niWorld)
	}{
		{"no genesis", func(w *niWorld) { w.net.GenesisURL, w.net.GenesisSHA256 = "", "" }},
		{"no seeds", func(w *niWorld) { w.net.Seeds = nil }},
		{"no gas price outside the testnet", func(w *niWorld) { w.net.MinGasPrice = "" }},
		{"a zero gas price outside the testnet", func(w *niWorld) { w.net.MinGasPrice = "0udndr" }},
		{"a home TOML cannot take", func(w *niWorld) { w.home += " x" }},
	} {
		w := newNIWorld(t)
		c.edit(w)
		if err := w.run(); err == nil || len(w.gets) != 0 || w.inits != 0 {
			t.Fatalf("%s: %v, asked %v", c.name, err, w.gets)
		}
	}
	w := newNIWorld(t)
	w.net.ChainID, w.net.MinGasPrice = "dendra-testnet", ""
	w.answers = map[string]string{}
	w.net.StateSyncRPC = nil
	g := strings.Replace(niGenesis, niChain, "dendra-testnet", 1)
	w.answers[niGenURL], w.net.GenesisSHA256 = g, sha(g)
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	has(t, w.read("app.toml"), `minimum-gas-prices = "0udndr"`)
}

// Candidates are available to the witness client while the prepared home has no public address.
func TestNodeInitExternalAddress(t *testing.T) {
	writeUPnP := func(w *niWorld, body string) {
		body = strings.Replace(body, "{", fmt.Sprintf("{\"checked_at\":%d,", time.Now().Unix()), 1)
		if err := os.WriteFile(filepath.Join(w.home, "..", "upnp.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, env, upnp, want string
	}{
		{"a public address", "198.51.100.4:26656", "", "198.51.100.4:26656"},
		{"a DNS name", "node.example.org:26656", "", "node.example.org:26656"},
		{"a private address", testaddr.Host("192.168.1.0/24", 20) + ":26656", "", ""},
		{"a carrier-NAT address", testaddr.Host("100.64.3.0/24", 2) + ":26656", "", ""},
		{"the edge of carrier NAT, which is public", testaddr.Host("100.128.0.0/24", 1) + ":26656", "", testaddr.Host("100.128.0.0/24", 1) + ":26656"},
		{"a loopback", "127.0.0.1:26656", "", ""},
		{"an IPv6 address", "[2606:4700:4700::1111]:26656", "", "[2606:4700:4700::1111]:26656"},
		{"no port", "198.51.100.4", "", ""},
		{"a port out of range", "198.51.100.4:70000", "", ""},
		{"the gateway's address", "", `{"state":"mapped","external_address":"203.0.113.9:26656"}`, "203.0.113.9:26656"},
		{"the environment before the gateway", "198.51.100.4:26656", `{"state":"mapped","external_address":"203.0.113.9:26656"}`, "198.51.100.4:26656"},
		{"a private environment falls to the gateway", testaddr.Host("10.0.0.0/24", 2) + ":26656", `{"state":"mapped","external_address":"203.0.113.9:26656"}`, "203.0.113.9:26656"},
		{"a failed forward", "", `{"state":"failed","why":"no gateway"}`, ""},
		{"a mapped result with a private address", "", `{"state":"mapped","external_address":"` + testaddr.Host("192.168.0.0/24", 2) + `:26656"}`, ""},
		{"a result that does not read", "", `{"state":`, ""},
	} {
		w := newNIWorld(t)
		if err := os.MkdirAll(w.home, 0o700); err != nil {
			t.Fatal(err)
		}
		if c.env != "" {
			w.env["DENDRA_EXTERNAL_ADDRESS"] = c.env
		}
		if c.upnp != "" {
			writeUPnP(w, c.upnp)
		}
		if err := w.run(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		t.Setenv("DENDRA_EXTERNAL_ADDRESS", c.env)
		t.Setenv("DENDRA_ROUTER_RESULT", filepath.Join(w.home, "..", "upnp.json"))
		if got := mesh.Candidate(time.Now()); got != c.want {
			t.Errorf("%s: candidate %q want %q", c.name, got, c.want)
		}
		has(t, w.read("config.toml"), `external_address = ""`)

	}
}

// The verb on a prepared home: it reads the settings and the signed network file, asks nothing, and with --then-start
// becomes `dendrad start` on the home, with the closed environment and the memory bound of the runtime.
func TestNodeInitCLIStartsTheNode(t *testing.T) {
	w := newNIWorld(t)
	if err := w.run(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	networks := filepath.Join(dir, "networks")
	if err := os.Mkdir(networks, 0o700); err != nil {
		t.Fatal(err)
	}
	decl := "chain_id=" + niChain + "\nnode=https://api.example/rpc\nrelay=https://relay.example\nmin_gas_price=0.0025udndr\n" +
		"genesis_url=" + niGenURL + "\ngenesis_sha256=" + sha(niGenesis) + "\nseeds=" + niSeedA + "," + niSeedB + "\n"
	if err := os.WriteFile(filepath.Join(networks, "mainnet.conf"), []byte(decl), 0o644); err != nil {
		t.Fatal(err)
	}
	netsigtest.Sign(t, networks, "mainnet")
	conf := filepath.Join(dir, "dendra-miner.conf")
	if err := os.WriteFile(conf, []byte("network=mainnet\nlocal_node=tcp://127.0.0.1:26657\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "dendrad"), []byte("#!/bin/sh\nexit 9\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOMEMLIMIT", "2700MiB")
	t.Setenv("DENDRA_MINER_PASSPHRASE", "secret-passphrase")
	var gotBin string
	var gotArgv, gotEnv []string
	old := startNode
	startNode = func(b string, argv, env []string) error { gotBin, gotArgv, gotEnv = b, argv, env; return nil }
	t.Cleanup(func() { startNode = old })

	args := []string{"--config", conf, "--networks", networks, "--home", w.home}
	if rc := nodeInitCLI(args); rc != exitStopped || gotArgv != nil {
		t.Fatalf("without --then-start: exit %d, started %v", rc, gotArgv)
	}
	if rc := nodeInitCLI(append(args, "--then-start")); rc != exitStopped {
		t.Fatalf("exit %d", rc)
	}
	env := strings.Join(gotEnv, "\n")
	if gotBin != filepath.Join(bin, "dendrad") || strings.Join(gotArgv, " ") != "dendrad start --home "+w.home ||
		!strings.Contains(env, "GOMEMLIMIT=2700MiB") || strings.Contains(env, "secret-") || !strings.Contains(env, "PATH=") {
		t.Fatalf("started %s %q with\n%s", gotBin, gotArgv, env)
	}
	recordPath := filepath.Join(w.home, "config", nodeRecordName)
	rec, err := readNodeRecord(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	rec.SnapshotFloor = 200
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(recordPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if rc := nodeInitCLI(append(args, "--then-start")); rc != exitStopped || !strings.HasSuffix(strings.Join(gotArgv, " "), "--min-snapshot-height 200") {
		t.Fatal("the snapshot floor did not reach dendrad")
	}
	t.Run("seed-only declaration keeps persistent bootstrap", func(t *testing.T) {
		has(t, w.read("config.toml"), `seeds = ""`, `persistent_peers = "`+niSeedA+","+niSeedB+`"`)
	})
	t.Run("a persistent identity takes precedence over its seed address", func(t *testing.T) {
		persistent := strings.SplitN(niSeedA, "@", 2)[0] + "@alternate.example:26656"
		file := filepath.Join(networks, "mainnet.conf")
		if err := os.WriteFile(file, []byte(decl+"persistent_peers="+persistent+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, networks, "mainnet")
		if rc := nodeInitCLI(append(args, "--then-start")); rc != exitStopped {
			t.Fatalf("exit %d", rc)
		}
		has(t, w.read("config.toml"), `seeds = "`+niSeedB+`"`, `persistent_peers = "`+persistent+`"`)
	})
	for _, bad := range [][]string{
		{"--config", conf, "--networks", networks},
		{"--config", conf, "--networks", networks, "--home", "relative/node"},
		{"--config", filepath.Join(dir, "absent.conf"), "--networks", networks, "--home", w.home},
	} {
		gotArgv = nil
		if rc := nodeInitCLI(bad); rc != exitRefused || gotArgv != nil {
			t.Fatalf("%q: exit %d, started %v", bad, rc, gotArgv)
		}
	}
	oldUID := effectiveUID
	effectiveUID = func() int { return 0 }
	defer func() { effectiveUID = oldUID }()
	if rc := nodeInitCLI(append(args, "--then-start")); rc != exitRefused {
		t.Fatalf("as root: exit %d", rc)
	}
}

func TestNodeRejectsStaleMapping(t *testing.T) {
	w := newNIWorld(t)
	path := filepath.Join(w.home, "..", "upnp.json")
	t.Setenv("DENDRA_EXTERNAL_ADDRESS", "")
	t.Setenv("DENDRA_ROUTER_RESULT", path)
	for _, at := range []int64{0, time.Now().Add(-4 * time.Minute).Unix(), time.Now().Add(time.Hour).Unix()} {
		data := fmt.Sprintf(`{"state":"mapped","external_address":"203.0.113.1:26656","checked_at":%d}`, at)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if got := mesh.Candidate(time.Now()); got != "" {
			t.Fatal("stale address announced", got)
		}
	}
}
func TestStatusRequiresCurrentProof(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status")
	now := time.Unix(1000, 0)
	if got := readMeshStatus(path, false, now)["process"]; got != "disabled" {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		at, expires int
		want        string
	}{{700, 5000, "not measured"}, {990, 999, "proof expired"}, {990, 1100, "verified reachable"}} {
		data := fmt.Sprintf(`{"process":"running","inbound_status":"verified reachable","checked_at":%d,"proof_expires":%d}`, tc.at, tc.expires)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if got := readMeshStatus(path, true, now)["inbound_status"]; got != tc.want {
			t.Fatal("proof status", got, tc.want)
		}
	}
}
func TestMeshStatusWithdrawsExpiredAnnouncement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	data := `{"process":"running","inbound_status":"proof expired","address":"203.0.113.7:26656","checked_at":1000,"announcement_status":"saved callback","announcement_expires":1010}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readMeshStatus(path, true, time.Unix(1009, 0))["address"]; got != "203.0.113.7:26656" {
		t.Fatalf("current announcement %v", got)
	}
	block := readMeshStatus(path, true, time.Unix(1010, 0))
	if block["address"] != nil || block["announcement_status"] != "saved announcement expired" {
		t.Fatalf("expired announcement: %v", block)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(data, `,"announcement_expires":1010`, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readMeshStatus(path, true, time.Unix(1009, 0))["address"]; got != nil {
		t.Fatalf("announcement without a deadline: %v", got)
	}
}
