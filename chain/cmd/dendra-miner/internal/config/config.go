// Package config reads the miner's settings file and the kit's network file.
//
// One line per setting, `key=value`, `#` starts a comment line. An unknown key, a key given twice, a line
// without `=`, or a value that does not parse is a refusal that names the key and the line: the class of
// defect the kit audit names (a variable the compose file forgot to pass, an empty default that breaks a
// conversion, docker-compose.yml:263-269 and :298-309) becomes a startup refusal instead of a silent default.
// A key that is absent takes its default from Defaults, the only place a default is written.
package config

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/judgerole"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig"
)

// MaxFileBytes bounds a settings or network file.
const MaxFileBytes = 64 << 10

// DefaultPath is where the image mounts the settings file, read-only.
const DefaultPath = "/data/config/dendra-miner.conf"

// Settings are the fourteen operator settings of the miner.
type Settings struct {
	Network string
	Node    string // "" is the node of the network file
	// LocalNode is the full node of this machine (local_node, written by install.sh when the node runs here): the
	// miner uses it while it is synced and the node above otherwise (chaincli.NodeChoice). A loopback address
	// only: the node shares the miner's network namespace (deploy/mainnet-miner/docker-compose.node.yml). "" is none.
	LocalNode   string
	Engine      string
	Models      []string // nil is "auto"
	Judge       string   // off, on or auto
	JudgeEngine string
	Owner       string
	// Wallet is the address the chain pays this miner's income to: the payout_address its registration carries
	// (create-miner --payout-address) and update-miner writes when the record holds another one. "" writes none.
	Wallet string
	// StakeMax caps the stake read on the chain (B3: 0 < amt <= `CAP`), in udndr. StakeAuto is the setting's default,
	// auto: the cap is the minimum of the miner's role read on the chain (R275), so that the kit stakes what the chain
	// asks and never more; StakeMax is then 0. An owner's registration reads auto as no cap below min_stake.
	StakeMax  uint64
	StakeAuto bool
	// AutoStake is the setting auto_stake (on by default, install.sh --no-auto-stake writes off): the kit stakes the
	// stake the chain requires each day out of this machine's income, up to the role's minimum (R273, R275).
	AutoStake  bool
	Slot       int
	AlertURL   string
	AppListen  string
	sources    map[string]string
	effective  map[string]string
	SourcePath string
}

// Nodes resolves the public chain address and the optional local RPC. Older settings
// used node= for a local RPC before local_node= was introduced.
var witnessURL = regexp.MustCompile(`^https://(?:\[[A-Fa-f0-9:]+\]|[a-zA-Z0-9.-]+)(?::[0-9]{1,5})?/[a-zA-Z0-9_./-]+$`)

func (s *Settings) Nodes(n *Network) (remote, local string) {
	remote, local = n.Node, s.LocalNode
	if s.Node == "" {
		return remote, local
	}
	u, err := url.Parse(s.Node)
	if err == nil && wire.LocalHost(u.Hostname()) {
		if local == "" {
			local = s.Node
		}
		return remote, local
	}
	return s.Node, local
}

// Defaults are the values an absent key takes.
var Defaults = map[string]string{
	"network":      "mainnet",
	"node":         "",
	"local_node":   "",
	"engine":       "http://ollama:11434",
	"models":       "auto",
	"judge":        "auto",
	"judge_engine": "http://ollama-cpu:11434",
	"owner":        "",
	"wallet":       "",
	"stake_max":    "auto",
	"auto_stake":   "on",
	"slot":         "0",
	"alert_url":    "",
	"app_listen":   "127.0.0.1:8095",
}

var (
	networkName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,49}$`)
	modelID     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
	chainID     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,49}$`)
)

// Error is a refusal of the settings or network file, with the key it is about.
type Error struct {
	File, Key string
	Line      int
	Why       string
	// Err is the cause when the refusal has one a caller tests (wire.ErrClearRemote); Why already says it.
	Err error
}

// Unwrap is the cause of the refusal, or nil.
func (e *Error) Unwrap() error { return e.Err }

func (e *Error) Error() string {
	where := filepath.Base(e.File)
	if e.Line > 0 {
		where += ":" + strconv.Itoa(e.Line)
	}
	if e.Key != "" {
		return fmt.Sprintf("%s: %s: %s", where, e.Key, e.Why)
	}
	return fmt.Sprintf("%s: %s", where, e.Why)
}

// pairs reads key=value lines, refusing malformed lines and repeated keys.
func pairs(path string, data []byte, known map[string]bool) (map[string]string, map[string]int, error) {
	if len(data) > MaxFileBytes {
		return nil, nil, &Error{File: path, Why: "file exceeds " + strconv.Itoa(MaxFileBytes) + " bytes"}
	}
	values, lines := map[string]string{}, map[string]int{}
	s := bufio.NewScanner(bytes.NewReader(data))
	s.Buffer(make([]byte, 0, 4096), MaxFileBytes)
	n := 0
	for s.Scan() {
		n++
		raw := strings.TrimRight(s.Text(), "\r")
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, nil, &Error{File: path, Line: n, Why: "line is not key=value"}
		}
		if !known[k] {
			return nil, nil, &Error{File: path, Line: n, Key: k, Why: "unknown key"}
		}
		if first, dup := lines[k]; dup {
			return nil, nil, &Error{File: path, Line: n, Key: k, Why: "given twice (first at line " + strconv.Itoa(first) + ")"}
		}
		values[k] = strings.TrimSpace(v)
		lines[k] = n
	}
	if err := s.Err(); err != nil {
		return nil, nil, &Error{File: path, Why: err.Error()}
	}
	return values, lines, nil
}

func httpURL(v string) error {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("not an http(s) URL")
	}
	return nil
}

// httpsURL is httpURL held to https, the scheme written in lowercase as the installer and
// deploy/networks/declaration.sh match it (url.Parse would lowercase HTTPS:// and accept it alone).
func httpsURL(v string) error {
	if !strings.HasPrefix(v, "https://") || httpURL(v) != nil {
		return errors.New("not an https URL: the network-info file is read over TLS only")
	}
	return nil
}

func nodeURL(v string) error {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "tcp" && u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("not a tcp, http or https node address")
	}
	return wire.CheckTransport(v)
}

// localNodeURL is the address of this machine's node: tcp:// or http:// to a loopback host (wire.LocalHost) with a
// port, and nothing after it. https is refused: no certificate names 127.0.0.1, and the node's RPC never leaves the
// shared namespace.
func localNodeURL(v string) error {
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "tcp" && u.Scheme != "http") || u.User != nil || u.Opaque != "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || !wire.LocalHost(u.Hostname()) {
		return errors.New("not a tcp:// or http:// address of this machine (a loopback address or localhost)")
	}
	if p, e := strconv.Atoi(u.Port()); e != nil || p < 1 || p > 65535 || !digitsOnly(u.Port()) {
		return errors.New("has no port from 1 to 65535")
	}
	return nil
}

// networkURL is httpURL held to the transport rule (wire.CheckTransport, G76): an address of the network in
// clear names this machine or a service of the kit's own network, never a remote host.
func networkURL(v string) error {
	if err := httpURL(v); err != nil {
		return err
	}
	return wire.CheckTransport(v)
}

// Load reads the settings file at path. An absent file is a refusal: the network decides what is signed,
// and a default network chosen in silence is the wrong-chain mistake the chain id rule exists to prevent.
func Load(path string) (*Settings, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, &Error{File: path, Why: "unreadable: " + err.Error()}
	}
	return Parse(path, data)
}

// Parse reads the settings from data; path is only used to name the file in a refusal.
func Parse(path string, data []byte) (*Settings, error) {
	known := map[string]bool{}
	for k := range Defaults {
		known[k] = true
	}
	given, lines, err := pairs(path, data, known)
	if err != nil {
		return nil, err
	}
	s := &Settings{sources: map[string]string{}, effective: map[string]string{}, SourcePath: path}
	for k, d := range Defaults {
		v, ok := given[k]
		s.sources[k] = "default"
		if ok {
			s.sources[k] = "file"
		} else {
			v = d
		}
		s.effective[k] = v
		fail := func(why string) error { return &Error{File: path, Line: lines[k], Key: k, Why: why} }
		switch k {
		case "network":
			if !networkName.MatchString(v) {
				return nil, fail("not a network name")
			}
			s.Network = v
		case "node":
			if v != "" {
				if e := nodeURL(v); e != nil {
					return nil, &Error{File: path, Line: lines[k], Key: k, Why: e.Error(), Err: e}
				}
			}
			s.Node = v
		case "local_node":
			if v != "" {
				if e := localNodeURL(v); e != nil {
					return nil, fail(e.Error())
				}
			}
			s.LocalNode = v
		case "engine", "judge_engine":
			if e := httpURL(v); e != nil {
				return nil, fail(e.Error())
			}
			if k == "engine" {
				s.Engine = v
			} else {
				s.JudgeEngine = v
			}
		case "models":
			if v == "auto" {
				break
			}
			seen := map[string]bool{}
			for _, id := range strings.Split(v, ",") {
				id = strings.TrimSpace(id)
				if !modelID.MatchString(id) || id == "auto" || seen[id] {
					return nil, fail("not auto or a list of distinct model ids")
				}
				seen[id] = true
				s.Models = append(s.Models, id)
			}
		case "judge":
			if v != "off" && v != "on" && v != "auto" {
				return nil, fail("not off, on or auto")
			}
			s.Judge = v
		case "owner":
			if v != "" {
				if why := OwnerAddressWhy(v); why != "" {
					return nil, fail(why)
				}
			}
			s.Owner = v
		case "wallet":
			if v != "" {
				if why := PayoutAddressWhy(v); why != "" {
					return nil, fail(why)
				}
			}
			s.Wallet = v
		case "stake_max":
			if v == "auto" {
				s.StakeAuto = true
				break
			}
			n, e := strconv.ParseUint(v, 10, 64)
			if e != nil || !digitsOnly(v) {
				return nil, fail("not auto or a whole number of udndr")
			}
			s.StakeMax = n
		case "auto_stake":
			if v != "on" && v != "off" {
				return nil, fail("not on or off")
			}
			s.AutoStake = v == "on"
		case "slot":
			n, e := strconv.Atoi(v)
			if e != nil || !digitsOnly(v) || n > 63 {
				return nil, fail("not a card number from 0 to 63")
			}
			s.Slot = n
		case "alert_url":
			if v != "" {
				if e := httpURL(v); e != nil {
					return nil, fail(e.Error())
				}
			}
			s.AlertURL = v
		case "app_listen":
			host, port, e := net.SplitHostPort(v)
			p, pe := strconv.Atoi(port)
			if e != nil || pe != nil || p < 1 || p > 65535 || (host != "" && net.ParseIP(host) == nil && host != "localhost") {
				return nil, fail("not host:port")
			}
			s.AppListen = v
		}
	}
	// The installed CPU judge has one engine and never takes work jobs.
	if s.Network == "mainnet" && os.Getenv("DENDRA_CPU_JUDGE") == "1" && s.Judge == "on" && s.Engine == "http://ollama-cpu:11434" && s.Engine == s.JudgeEngine {
		s.Models = []string{judgerole.DefaultModel}
	}
	if s.Engine == s.JudgeEngine && !s.CPUJudgeOnly() {
		return nil, &Error{File: path, Key: "judge_engine", Line: lines["judge_engine"], Why: "the judge needs its own engine, not the miner's"}
	}
	return s, nil
}

// CPUJudgeOnly shares the judge engine for verification and presence on a machine without a mining card.
func (s *Settings) CPUJudgeOnly() bool {
	return s.Judge == "on" && s.Engine == s.JudgeEngine && len(s.Models) == 1 && s.Models[0] == judgerole.DefaultModel
}

func digitsOnly(v string) bool {
	if v == "" {
		return false
	}
	for _, r := range v {
		if r < '0' || r > '9' {
			return false
		}
	}
	return v == "0" || v[0] != '0'
}

// Setting is one effective value and where it came from, for `status --json`.
type Setting struct {
	Key, Value, Source string
}

// Effective lists every setting, sorted by key.
func (s *Settings) Effective() []Setting {
	out := make([]Setting, 0, len(s.effective))
	for k, v := range s.effective {
		out = append(out, Setting{k, v, s.sources[k]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Network is the kit's description of one network: the chain id it signs for and where it is served.
// HWReportURL is the hardware registry the private hardware report goes to (hw_report_url, R194: read from the
// signed network file, never compiled into the binary); "" sends none. MinGasPrice is the minimum gas price the
// kit pays at (min_gas_price, G51), with the node's grammar (chaincli.GasPrice); "" declares none, which
// chaincli.GasPrice refuses outside the running testnet. StateSyncRPC lists the https RPC servers a node of this kit
// takes its state sync trust point from (statesync_rpc, comma-separated, R274: never from the network-info file);
// AccountURL is the account service that opens a new key's account (account_url, R273 e); "" names none.
// GenesisURL and GenesisSHA256 are the genesis a node of this kit starts from (genesis_url, https only, and
// genesis_sha256, the digest of its bytes): the digest travels in this signed file, never beside the genesis on the
// host that serves it. Seeds are the peers such a node dials first (seeds, <node id>@<host>:<port>, comma-separated).
// None of the three is required to read the file; node_init.go::prepareNodeHome refuses a node without them.
type Network struct {
	Name, ChainID, Node, Relay, CapacityURL, ConfigURL, HWReportURL, MinGasPrice string
	StateSyncRPC                                                                 []string
	AccountURL                                                                   string
	GenesisURL, GenesisSHA256                                                    string
	Seeds, PersistentPeers, Witnesses                                            []string
}

// MaxSeeds bounds the seeds line of a network file.
const MaxSeeds = 16

var (
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// seedPeer is a CometBFT peer address: the node id (40 lowercase hex digits), a DNS name or an IPv4 address,
	// and a port.
	seedPeer = regexp.MustCompile(`^[0-9a-f]{40}@([A-Za-z0-9](?:[A-Za-z0-9.-]{0,251}[A-Za-z0-9])?|\[[a-fA-F0-9:]+\]):([0-9]{1,5})$`)
)

// seedList reads the seeds line: distinct peers of the form seedPeer, a port from 1024 to 65535, MaxSeeds at most.
func seedList(v string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		m := seedPeer.FindStringSubmatch(p)
		if m == nil {
			return nil, errors.New("not a list of <node id>@<host>:<port> peers")
		}
		if n, e := strconv.Atoi(m[2]); e != nil || n < 1024 || n > 65535 || !digitsOnly(m[2]) {
			return nil, errors.New("a peer has no port from 1024 to 65535")
		}
		if strings.HasPrefix(m[1], "[") && net.ParseIP(strings.Trim(m[1], "[]")) == nil {
			return nil, errors.New("invalid IPv6 peer")
		}
		id, _, _ := strings.Cut(p, "@")
		if seen[id] {
			return nil, errors.New("a peer is named twice")
		}
		seen[id] = true
		out = append(out, p)
	}
	if len(out) > MaxSeeds {
		return nil, fmt.Errorf("more than %d peers", MaxSeeds)
	}
	return out, nil
}

// NetworkDir is where the image keeps one file per network, inside the tree the kit updater verifies.
const NetworkDir = "/app/networks"

// SignersFile is the signers file the network files of dir are verified with: beside dir, not inside it
// (/app/RELEASE_SIGNERS for NetworkDir), so that a directory mounted over the network directory cannot bring
// the key its files are verified with.
func SignersFile(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	return filepath.Join(filepath.Dir(filepath.Clean(dir)), netsig.SignersName)
}

// readBounded reads at most limit bytes of path, and refuses a longer file.
func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("exceeds %d bytes", limit)
	}
	return b, nil
}

// LoadNetwork reads <dir>/<name>.conf. chain_id, node and relay are required; the chain id read here is the
// one transactions are signed for, and the node only confirms it (chaincli.PinChainID).
//
// The file must carry the release key's signature (G102): <dir>/<name>.conf.sig, an SSH signature under the
// namespace dendra-network by a key SignersFile(dir) allows under it, of the file's bytes framed with its
// network's name (netsig.Payload). The form is read first, so that a file not filled in yet is refused by the
// key it lacks, as deploy/mainnet-miner/install.sh refuses it; no value is answered before the signature holds.
func LoadNetwork(dir, name string) (*Network, error) {
	n, content, err := parseNetwork(dir, name)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, name+".conf")
	sigPath := path + netsig.SigSuffix
	sig, err := readBounded(sigPath, netsig.MaxSigBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, &Error{File: path, Key: "signature", Why: "not signed: " + filepath.Base(sigPath) + " is absent"}
		}
		return nil, &Error{File: sigPath, Key: "signature", Why: "unreadable: " + err.Error()}
	}
	signersPath := SignersFile(dir)
	signers, err := readBounded(signersPath, netsig.MaxSignersBytes)
	if err != nil {
		return nil, &Error{File: signersPath, Key: "signature", Why: "signers file unreadable: " + err.Error()}
	}
	if _, err := netsig.Verify(signers, name, content, sig); err != nil {
		return nil, &Error{File: sigPath, Key: "signature", Why: err.Error()}
	}
	return n, nil
}

// parseNetwork reads the form of <dir>/<name>.conf and answers it with the bytes read.
func parseNetwork(dir, name string) (*Network, []byte, error) {
	if !networkName.MatchString(name) {
		return nil, nil, &Error{File: name, Key: "network", Why: "not a network name"}
	}
	path := filepath.Join(dir, name+".conf")
	data, err := readBounded(path, MaxFileBytes)
	if err != nil {
		return nil, nil, &Error{File: path, Why: "network file unreadable: " + err.Error()}
	}
	known := map[string]bool{"chain_id": true, "node": true, "relay": true, "capacity_url": true, "config_url": true, "hw_report_url": true,
		"min_gas_price": true, "statesync_rpc": true, "account_url": true, "genesis_url": true, "genesis_sha256": true, "seeds": true, "persistent_peers": true, "p2p_witnesses": true}
	given, lines, err := pairs(path, data, known)
	if err != nil {
		return nil, nil, err
	}
	n := &Network{Name: name, ChainID: given["chain_id"], Node: given["node"], Relay: strings.TrimRight(given["relay"], "/"),
		CapacityURL: given["capacity_url"], ConfigURL: given["config_url"], HWReportURL: strings.TrimRight(given["hw_report_url"], "/"),
		MinGasPrice: given["min_gas_price"], AccountURL: given["account_url"]}
	if !chainID.MatchString(n.ChainID) || strings.Contains(n.ChainID, "/") {
		return nil, nil, &Error{File: path, Line: lines["chain_id"], Key: "chain_id", Why: "not a chain id"}
	}
	// A declared price is judged as the kit will use it, and as a price above zero whatever the chain: a
	// network that runs at zero declares nothing (the running testnet), it never writes a zero.
	if n.MinGasPrice != "" {
		if _, e := chaincli.GasPrice("", n.MinGasPrice); e != nil {
			return nil, nil, &Error{File: path, Line: lines["min_gas_price"], Key: "min_gas_price", Why: e.Error()}
		}
	}
	if e := nodeURL(n.Node); e != nil {
		return nil, nil, &Error{File: path, Line: lines["node"], Key: "node", Why: e.Error(), Err: e}
	}
	// config_url names the network-info file the kit floor and the consensus epoch are read from (G33): https only.
	// The relay and the registries are network addresses: https, or clear to a local host only (G76).
	for _, f := range []struct {
		key, v   string
		required bool
		check    func(string) error
	}{{"relay", n.Relay, true, networkURL}, {"capacity_url", n.CapacityURL, false, networkURL}, {"config_url", n.ConfigURL, false, httpsURL},
		{"hw_report_url", n.HWReportURL, false, networkURL}, {"account_url", n.AccountURL, false, networkURL}} {
		if f.v == "" && !f.required {
			continue
		}
		if e := f.check(f.v); e != nil {
			return nil, nil, &Error{File: path, Line: lines[f.key], Key: f.key, Why: e.Error(), Err: e}
		}
	}
	// The trust point of a state sync is a block hash read over TLS from servers the signed file names: https only,
	// one to four of them, as deploy/join.sh::statesync_rpc_list reads them.
	if v := given["statesync_rpc"]; v != "" {
		for _, u := range strings.Split(v, ",") {
			u = strings.TrimRight(strings.TrimSpace(u), "/")
			if e := httpsURL(u); e != nil {
				return nil, nil, &Error{File: path, Line: lines["statesync_rpc"], Key: "statesync_rpc", Why: "not a list of https URLs"}
			}
			n.StateSyncRPC = append(n.StateSyncRPC, u)
		}
		if len(n.StateSyncRPC) > 4 {
			return nil, nil, &Error{File: path, Line: lines["statesync_rpc"], Key: "statesync_rpc", Why: "more than four servers"}
		}
	}
	// The genesis is read over TLS, and its digest is written in lowercase, as deploy/networks/genesis_pin.sh
	// answers it: the two come together or not at all, since a genesis without its digest cannot be checked.
	if v := given["genesis_url"]; v != "" {
		if e := httpsURL(v); e != nil {
			return nil, nil, &Error{File: path, Line: lines["genesis_url"], Key: "genesis_url", Why: "not an https URL: the genesis is read over TLS only"}
		}
		n.GenesisURL = v
	}
	if v := given["genesis_sha256"]; v != "" {
		if !sha256Hex.MatchString(v) {
			return nil, nil, &Error{File: path, Line: lines["genesis_sha256"], Key: "genesis_sha256", Why: "not a sha256 in 64 lowercase hex digits"}
		}
		n.GenesisSHA256 = v
	}
	if (n.GenesisURL == "") != (n.GenesisSHA256 == "") {
		key := "genesis_sha256"
		if n.GenesisURL == "" {
			key = "genesis_url"
		}
		return nil, nil, &Error{File: path, Line: lines[key], Key: key, Why: "genesis_url and genesis_sha256 are declared together or not at all"}
	}
	for key, dest := range map[string]*[]string{"seeds": &n.Seeds, "persistent_peers": &n.PersistentPeers} {
		if v := given[key]; v != "" {
			peers, e := seedList(v)
			if e != nil {
				return nil, nil, &Error{File: path, Line: lines[key], Key: key, Why: e.Error()}
			}
			*dest = peers
		}
	}
	if v := given["p2p_witnesses"]; v != "" {
		keys := map[string]bool{}
		for _, entry := range strings.Split(v, ",") {
			uri, key, found := strings.Cut(entry, "#")
			if !found || keys[key] || !witnessURL.MatchString(uri) || !sha256Hex.MatchString(key) || httpsURL(uri) != nil || len(n.Witnesses) >= 4 {
				return nil, nil, &Error{File: path, Line: lines["p2p_witnesses"], Key: "p2p_witnesses", Why: "expected up to four HTTPS endpoints with an Ed25519 public key"}
			}
			keys[key] = true
			n.Witnesses = append(n.Witnesses, entry)
		}
	}
	return n, data, nil
}
