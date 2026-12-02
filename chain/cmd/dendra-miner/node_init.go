package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

func init() { verbs["node-init"] = nodeInitCLI }

// The settings of the full node of the kit (R274). Each is a choice written here once, read by the benches of
// node_init_test.go.
const (
	// nodeBlockSeconds is the chain's cadence (timeout_commit, docker/entrypoint-chain.sh and docker/node-join.sh).
	nodeBlockSeconds = 5
	// nodeKeptBlocks is about two weeks of blocks at that cadence (R274 a): 14 * 86400 / 5 = 241920. It is both the
	// state the node keeps (pruning-keep-recent) and the blocks it keeps (min-retain-blocks), so that every block the
	// node serves has its state beside it. The nodes of the project keep everything; they are not set up here.
	nodeKeptBlocks = 14 * 24 * 3600 / nodeBlockSeconds
	// nodePruningInterval is the SDK's own interval for its default strategy (pruning every 10 blocks); the SDK
	// refuses a smaller one (store/pruning/types/options.go::Validate).
	nodePruningInterval = 10
	// nodeSnapshotInterval and nodeSnapshotKeep are the snapshots every node of the kit writes and serves (R274): one
	// every 500 blocks (about 42 minutes, the interval docker/entrypoint-chain.sh gives the testnet's nodes), half the
	// trust lag a joiner takes (nodeTrustLag), so that the newest snapshot a peer offers sits above the joiner's trust
	// point; two kept, so that a joiner restoring the older one when a newer one is written can finish it (a snapshot
	// then lives about 84 minutes) for the disk of two copies of the state, not five as on the testnet.
	nodeSnapshotInterval = 500
	nodeSnapshotKeep     = 2
	// nodeP2PPort is the port the node listens on for its peers, and the one the kit forwards (upnp_cli.go).
	nodeP2PPort = 26656
	// nodeRPC is where the node's RPC listens: on the loopback of the namespace it shares with the miner, never
	// published (R274 d: the RPC stays local).
	nodeRPC = "tcp://127.0.0.1:26657"
	// nodeMoniker is the name the node gives its peers: the same on every machine, so that it says nothing of one.
	nodeMoniker = "dendra-kit"
	// nodeRecordName is the record node-init leaves in the home it prepared (config/), written last.
	nodeRecordName = "dendra-node-init.json"
	// genesisTimeout bounds the download of the genesis; wire.MaxHTTPBody bounds its size.
	genesisTimeout = 120 * time.Second
	// trustTimeout bounds one request of the trust point.
	trustTimeout = 30 * time.Second
)

// nodeRecord is what node-init wrote into a home it prepared: the chain and the genesis it is for, and how the node
// arrives (a state sync from the trust point, or a replay from the genesis). A home with a record is prepared: its
// genesis and its trust point are never changed again; the values the settings give are applied at every run.
type nodeRecord struct {
	ChainID       string      `json:"chain_id"`
	GenesisSHA256 string      `json:"genesis_sha256"`
	Arrival       string      `json:"arrival"`
	Trust         *trustPoint `json:"trust,omitempty"`
}

// nodeHome is one run of node-init: what it reads, and the functions that reach outside, which a bench replaces.
type nodeHome struct {
	home     string
	network  *config.Network
	getenv   func(string) string
	upnpFile string
	// get reads one https URL, at most limit bytes of it.
	get func(url string, limit int64) ([]byte, error)
	// initHome writes a new home's configuration and keys (`dendrad init`).
	initHome func(home, chainID string) error
	out      io.Writer
}

func (h *nodeHome) say(format string, a ...any) { fmt.Fprintf(h.out, "[node-init] "+format+"\n", a...) }

// errTransient is a refusal that a later start may not meet: a server that did not answer. Every other refusal is a
// fact of the settings, the network file or the home, which a restart does not change.
var errTransient = errors.New("not reached")

// prepareNodeHome prepares the home of this machine's node (R274): once, its genesis checked against the network
// file's digest and its arrival (a state sync from a trust point read over TLS, or a replay from the genesis); at every
// run, the values the settings and the environment give (seeds, external address, duplicate addresses, pruning,
// snapshots, minimum gas price). A run on a prepared home changes nothing else, and writes no file whose content is
// unchanged.
func prepareNodeHome(h *nodeHome) error {
	n := h.network
	if n.GenesisURL == "" || n.GenesisSHA256 == "" {
		return fmt.Errorf("the network file of %s declares no genesis (genesis_url, genesis_sha256): no node can start from it", n.Name)
	}
	if len(n.Seeds) == 0 {
		return fmt.Errorf("the network file of %s declares no seeds: the node would have nobody to dial", n.Name)
	}
	// The home is written into the node's configuration (the state sync's temp_dir): a path TOML takes unescaped.
	if !filepath.IsAbs(h.home) || !tomlSafeString.MatchString(h.home) {
		return fmt.Errorf("the home %q is not an absolute path of letters, digits and . _ - /", h.home)
	}
	price, err := chaincli.GasPrice(n.ChainID, n.MinGasPrice)
	if err != nil {
		return fmt.Errorf("the network file of %s: %w", n.Name, err)
	}
	if price == "" {
		price = "0udndr"
	}
	external := h.externalAddress()
	forward := h.getenv("DENDRA_WINDOWS_PORT_FORWARD")
	switch forward {
	case "", "nat", "mirrored":
	default:
		h.say("DENDRA_WINDOWS_PORT_FORWARD=%q is neither nat nor mirrored: read as absent", forward)
		forward = ""
	}
	cfg := filepath.Join(h.home, "config")
	recordPath := filepath.Join(cfg, nodeRecordName)
	rec, err := readNodeRecord(recordPath)
	if err != nil {
		return err
	}
	fresh := rec == nil
	if fresh {
		if rec, err = h.prepareOnce(cfg); err != nil {
			return err
		}
	} else if err := h.checkPrepared(cfg, rec); err != nil {
		return err
	}

	tmp := filepath.Join(h.home, "statesync-tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		return err
	}
	// Every string is built from parts checked above or by the network file's reader; one TOML cannot take unescaped
	// is refused before any file is edited.
	var bad error
	str := func(s string) string {
		v, err := tomlString(s)
		if err != nil && bad == nil {
			bad = err
		}
		return v
	}
	sets := []tomlSet{
		{"p2p", "laddr", str("tcp://0.0.0.0:" + strconv.Itoa(nodeP2PPort))},
		{"p2p", "seeds", str(strings.Join(n.Seeds, ","))},
		{"p2p", "external_address", str(external)},
		{"p2p", "allow_duplicate_ip", tomlBool(forward == "nat")},
		{"rpc", "laddr", str(nodeRPC)},
		// No profiler: the SDK's template listens on localhost:6060, which every process of the node's network
		// namespace reaches, and its heap dumps carry the node's p2p key (review A F3).
		{"rpc", "pprof_laddr", str("")},
		{"statesync", "enable", tomlBool(rec.Trust != nil)},
	}
	if rec.Trust != nil {
		// Two hosts at least (node_trust.go::deriveTrust), the two rpc_servers CometBFT asks (config.go:
		// ErrNotEnoughRPCServers).
		servers := rec.Trust.Servers
		sets = append(sets,
			tomlSet{"statesync", "rpc_servers", str(strings.Join(servers, ","))},
			tomlSet{"statesync", "trust_height", tomlInt(rec.Trust.Height)},
			tomlSet{"statesync", "trust_hash", str(rec.Trust.Hash)},
			// The chunks of a snapshot go to the node's volume, not to the container's /tmp, which is memory.
			tomlSet{"statesync", "temp_dir", str(tmp)})
	}
	app := []tomlSet{
		{"", "minimum-gas-prices", str(price)},
		{"", "pruning", str("custom")},
		{"", "pruning-keep-recent", str(strconv.Itoa(nodeKeptBlocks))},
		{"", "pruning-interval", str(strconv.Itoa(nodePruningInterval))},
		{"", "min-retain-blocks", tomlInt(nodeKeptBlocks)},
		{"state-sync", "snapshot-interval", tomlInt(nodeSnapshotInterval)},
		{"state-sync", "snapshot-keep-recent", tomlInt(nodeSnapshotKeep)},
	}
	if bad != nil {
		return bad
	}
	if err := h.edit(filepath.Join(cfg, "config.toml"), sets); err != nil {
		return err
	}
	if err := h.edit(filepath.Join(cfg, "app.toml"), app); err != nil {
		return err
	}
	if fresh {
		b, _ := json.MarshalIndent(rec, "", "  ")
		if err := wire.PrivateWrite(recordPath, append(b, '\n')); err != nil {
			return err
		}
		h.say("home prepared for %s (genesis %s, arrival: %s)", n.ChainID, n.GenesisSHA256, rec.Arrival)
	}
	return nil
}

// prepareOnce is the preparation of a home without a record: the trust point first (nothing is written when it is
// refused or not reached), then the configuration (`dendrad init`, when the home has none), then the genesis, read
// over TLS and checked against the network file's digest and chain id before it is installed.
func (h *nodeHome) prepareOnce(cfg string) (*nodeRecord, error) {
	n := h.network
	if _, err := os.Stat(filepath.Join(h.home, "data", "blockstore.db")); err == nil {
		return nil, fmt.Errorf("%s holds blocks but no %s: it was not prepared by node-init, and is not changed", h.home, nodeRecordName)
	}
	rec := &nodeRecord{ChainID: n.ChainID, GenesisSHA256: n.GenesisSHA256}
	state, why, tp := deriveTrust(n.StateSyncRPC, n.ChainID, nodeTrustLag, h.get)
	switch state {
	case trustAgree:
		rec.Arrival, rec.Trust = "state sync", tp
		h.say("state sync from block %d (%s)", tp.Height, why)
	case trustNone:
		rec.Arrival = "replay from the genesis"
		h.say("no state sync: %s", why)
	case trustUnknown:
		return nil, fmt.Errorf("%w: the trust point of the state sync: %s; nothing is written, the next start asks again", errTransient, why)
	default:
		return nil, fmt.Errorf("the trust point of the state sync is refused: %s; nothing is written", why)
	}
	genesis, err := h.get(n.GenesisURL, wire.MaxHTTPBody)
	if err != nil {
		return nil, fmt.Errorf("%w: the genesis %s (%v)", errTransient, n.GenesisURL, err)
	}
	if sum := sha256.Sum256(genesis); hex.EncodeToString(sum[:]) != n.GenesisSHA256 {
		return nil, fmt.Errorf("the genesis served at %s has the sha256 %s, not the %s the network file names: refused, nothing is written", n.GenesisURL, hex.EncodeToString(sum[:]), n.GenesisSHA256)
	}
	if id := genesisChainID(genesis); id != n.ChainID {
		return nil, fmt.Errorf("the genesis served at %s is for the chain %q, not %q", n.GenesisURL, id, n.ChainID)
	}
	if _, err := os.Stat(filepath.Join(cfg, "config.toml")); errors.Is(err, os.ErrNotExist) {
		if err := h.initHome(h.home, n.ChainID); err != nil {
			return nil, fmt.Errorf("dendrad init: %w", err)
		}
	} else if err != nil {
		return nil, err
	}
	if err := wire.PrivateWrite(filepath.Join(cfg, "genesis.json"), genesis); err != nil {
		return nil, err
	}
	return rec, nil
}

// checkPrepared holds a prepared home to its record and to the network file: the same chain, the same genesis
// digest, and a genesis file that still has it. A home of another chain or genesis is never rewritten here.
func (h *nodeHome) checkPrepared(cfg string, rec *nodeRecord) error {
	n := h.network
	if rec.ChainID != n.ChainID || rec.GenesisSHA256 != n.GenesisSHA256 {
		return fmt.Errorf("this home was prepared for the chain %q and the genesis %s, and the network file now names %q and %s: it is not changed; start the node from a new volume",
			rec.ChainID, rec.GenesisSHA256, n.ChainID, n.GenesisSHA256)
	}
	b, err := os.ReadFile(filepath.Join(cfg, "genesis.json"))
	if err != nil {
		return fmt.Errorf("the genesis of this home cannot be read: %w", err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != rec.GenesisSHA256 {
		return fmt.Errorf("the genesis of this home has the sha256 %s, not the %s it was prepared with: it is not changed", hex.EncodeToString(sum[:]), rec.GenesisSHA256)
	}
	return nil
}

// edit applies sets to one file of the home, and writes it only when its content changed, saying each change.
func (h *nodeHome) edit(path string, sets []tomlSet) error {
	old, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("the configuration of the node cannot be read: %w", err)
	}
	next, changed, err := applyTOML(filepath.Base(path), old, sets)
	if err != nil {
		return err
	}
	if len(changed) == 0 {
		return nil
	}
	for _, c := range changed {
		h.say("%s %s", filepath.Base(path), c)
	}
	return wire.PrivateWrite(path, next)
}

// readNodeRecord reads the record of a prepared home: nil when there is none, a refusal when it does not read.
func readNodeRecord(path string) (*nodeRecord, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec nodeRecord
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rec); err != nil || rec.ChainID == "" || rec.GenesisSHA256 == "" || rec.Arrival == "" ||
		(rec.Trust != nil && (rec.Trust.Height == 0 || !upperHash.MatchString(rec.Trust.Hash) || len(rec.Trust.Servers) == 0)) {
		return nil, fmt.Errorf("%s does not read as node-init's record: the home is not changed", path)
	}
	if rec.Trust != nil {
		hosts := map[string]bool{}
		for _, s := range rec.Trust.Servers {
			if !trustServer.MatchString(s) {
				return nil, fmt.Errorf("%s names a server that is not an https URL: the home is not changed", path)
			}
			hosts[trustHost(s)] = true
		}
		// The trust point deriveTrust takes stands on two hosts; a record on one is not its own.
		if len(hosts) < 2 {
			return nil, fmt.Errorf("%s names a trust point on %d host, not two: the home is not changed", path, len(hosts))
		}
	}
	return &rec, nil
}

// genesisChainID is the chain_id of a genesis document, or "" when it is not one JSON object that names one.
func genesisChainID(b []byte) string {
	var d struct {
		ChainID string `json:"chain_id"`
	}
	if err := json.Unmarshal(b, &d); err != nil {
		return ""
	}
	return d.ChainID
}

// externalAddress is the address the node gives its peers: DENDRA_EXTERNAL_ADDRESS when it is set and a public
// address, else the gateway's external address the upnp verb read, else none. An address peers cannot dial is never
// given (peers store and gossip what a node says), and it never stops the node: the node then dials out and is
// dialled by nobody, and that is logged.
func (h *nodeHome) externalAddress() string {
	if v := h.getenv("DENDRA_EXTERNAL_ADDRESS"); v != "" {
		if why := publicP2PAddress(v); why != "" {
			h.say("DENDRA_EXTERNAL_ADDRESS=%q is not given to peers: %s", v, why)
		} else {
			return v
		}
	}
	if h.upnpFile != "" {
		if r, ok := readUPnPResult(h.upnpFile); ok && r.State == upnpMapped {
			if why := publicP2PAddress(r.ExternalAddress); why == "" {
				return r.ExternalAddress
			}
		}
	}
	h.say("no external address: this node dials its peers and is dialled by none (port %d is not known to be open)", nodeP2PPort)
	return ""
}

var dnsName = regexp.MustCompile(`^([A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z]{2,63}$`)

// cgnat is the shared address space of carrier-grade NAT (RFC 6598): it looks routable and nobody outside can dial it.
var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// publicP2PAddress answers "" when v is an address peers can dial: <IPv4 or DNS name>:<port>, the IPv4 neither
// private, loopback, link-local, carrier-NAT, unspecified nor multicast. It answers why not otherwise.
func publicP2PAddress(v string) string {
	host, port, err := net.SplitHostPort(v)
	if err != nil {
		return "not host:port"
	}
	if p, e := strconv.Atoi(port); e != nil || p < 1 || p > 65535 || !digitsOnlyPort(port) {
		return "no port from 1 to 65535"
	}
	if ip := net.ParseIP(host); ip != nil {
		ip4 := ip.To4()
		if ip4 == nil {
			return "an IPv6 address, which the kit does not give its peers"
		}
		if !publicIPv4(ip4) {
			return "a private, loopback, link-local, carrier-NAT (100.64.0.0/10) or unspecified address, which peers cannot dial"
		}
		return ""
	}
	if !dnsName.MatchString(host) || len(host) > 253 {
		return "neither an IPv4 address nor a DNS name"
	}
	return ""
}

func publicIPv4(ip net.IP) bool {
	return !(ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() ||
		cgnat.Contains(ip) || ip[0] == 0 || ip.Equal(net.IPv4bcast))
}

func digitsOnlyPort(s string) bool {
	if s == "" || (len(s) > 1 && s[0] == '0') {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// httpsGet reads one https URL for node-init: held to the transport rule (wire.NetworkJSON), no redirect, at most
// limit bytes, an answer other than 200 refused.
func httpsGet(timeout time.Duration) func(string, int64) ([]byte, error) {
	return func(url string, limit int64) ([]byte, error) {
		if !strings.HasPrefix(url, "https://") {
			return nil, fmt.Errorf("%s is not an https URL", url)
		}
		b, code, err := wire.NetworkJSON("GET", url, nil, nil, timeout, limit)
		if err != nil {
			return nil, err
		}
		if code != 200 {
			return nil, fmt.Errorf("HTTP %d", code)
		}
		return b, nil
	}
}

// dendradInit is `dendrad init` of a new home: its configuration files, its node key and its validator key (which a
// node of the kit never uses to sign: it is not a validator).
func dendradInit(home, chainID string) error {
	r, err := chaincli.NewRunner()
	if err != nil {
		return err
	}
	_, stderr, err := r.Run("", "init", nodeMoniker, "--chain-id", chainID, "--home", home)
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr))
	}
	return nil
}

// nodeInitCLI is the verb node-init of the mainnet kit's node (deploy/mainnet-miner/docker-compose.node.yml): it
// prepares the node's home (prepareNodeHome) and, with --then-start, replaces itself with `dendrad start` on that
// home, so that the node's container prepares its home at every start, and a refusal there stops the node alone:
// the miner keeps the network's node (chaincli.NodeChoice).
func nodeInitCLI(args []string) int {
	flags := flag.NewFlagSet("dendra-miner node-init", flag.ContinueOnError)
	conf := flags.String("config", config.DefaultPath, "settings file")
	networks := flags.String("networks", config.NetworkDir, "directory of the kit's network files")
	home := flags.String("home", "", "the node's home (its volume)")
	upnp := flags.String("upnp", "", "the result the upnp verb wrote (optional)")
	start := flags.Bool("then-start", false, "start the node on the home once it is prepared")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || *home == "" || !filepath.IsAbs(*home) {
		fmt.Fprintln(os.Stderr, "node-init takes --home <absolute path>, and optionally --config, --networks, --upnp and --then-start")
		return exitRefused
	}
	if effectiveUID() == 0 {
		fmt.Fprintln(os.Stderr, "node-init refused: it does not run as root (uid 0); run it as the image's user 65532")
		return exitRefused
	}
	s, err := config.Load(*conf)
	if err != nil {
		fmt.Fprintln(os.Stderr, "node-init refused: settings:", err)
		return exitRefused
	}
	n, err := config.LoadNetwork(*networks, s.Network)
	if err != nil {
		fmt.Fprintln(os.Stderr, "node-init refused: network:", err)
		return exitRefused
	}
	h := &nodeHome{home: *home, network: n, getenv: os.Getenv, upnpFile: *upnp, get: httpsGet(trustTimeout),
		initHome: dendradInit, out: os.Stdout}
	// The genesis is larger than a status document and may come over a slow line: its own bound in time.
	genesisGet, trustGet := httpsGet(genesisTimeout), h.get
	h.get = func(url string, limit int64) ([]byte, error) {
		if url == n.GenesisURL {
			return genesisGet(url, limit)
		}
		return trustGet(url, limit)
	}
	if err := prepareNodeHome(h); err != nil {
		fmt.Fprintln(os.Stderr, "node-init refused:", err)
		if errors.Is(err, errTransient) {
			return exitFailed
		}
		return exitRefused
	}
	if !*start {
		return exitStopped
	}
	r, err := chaincli.NewRunner()
	if err != nil {
		fmt.Fprintln(os.Stderr, "node-init: dendrad:", err)
		return exitFailed
	}
	if err := startNode(r.Bin, []string{"dendrad", "start", "--home", *home}, nodeEnv(os.Getenv)); err != nil {
		fmt.Fprintln(os.Stderr, "node-init: dendrad start:", err)
		return exitFailed
	}
	return exitStopped
}

// nodeEnv is the environment of the node: the closed list of every dendrad the miner starts (chaincli.ChildEnv), and
// the Go runtime's memory bound when the compose file sets one (GOMEMLIMIT), so that the collector works harder
// before the container's limit is met.
func nodeEnv(getenv func(string) string) []string {
	env := chaincli.ChildEnv()
	for _, k := range []string{"GOMEMLIMIT", "GOGC"} {
		if v := getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}
