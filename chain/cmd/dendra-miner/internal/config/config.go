// Package config validates miner settings and signed network files. Malformed settings must fail.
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

const MaxFileBytes = 64 << 10

// DefaultPath is where the image mounts the settings file, read-only.
const DefaultPath = "/data/config/dendra-miner.conf"

type Settings struct {
	Network string
	Node    string // "" is the node of the network file
	// LocalNode is the optional local RPC endpoint.
	LocalNode   string
	Engine      string
	Models      []string // nil is "auto"
	Judge       string   // off, on or auto
	JudgeEngine string
	Owner       string
	// Wallet names the payout address.
	Wallet string
	// StakeMax is in udndr. In auto mode the chain determines the required stake.
	StakeMax   uint64
	StakeAuto  bool
	AutoStake  bool
	Slot       int
	AlertURL   string
	AppListen  string
	sources    map[string]string
	effective  map[string]string
	SourcePath string
}

// Nodes resolves the public and local RPC endpoints, including older installations.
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

// httpsURL requires a lowercase HTTPS scheme.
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

// localNodeURL restricts the local RPC to the kit's trusted addresses.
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

// networkURL applies the transport policy to an HTTP endpoint.
func networkURL(v string) error {
	if err := httpURL(v); err != nil {
		return err
	}
	return wire.CheckTransport(v)
}

// Load requires a settings file, even when every setting uses its default.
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
	for k, v := range Defaults {
		s.sources[k] = "default"
		if supplied, ok := given[k]; ok {
			v = supplied
			s.sources[k] = "file"
		}
		s.effective[k] = v
		if err := s.set(k, v, lines[k]); err != nil {
			return nil, err
		}
	}
	if s.Network == "mainnet" && os.Getenv("DENDRA_CPU_JUDGE") == "1" && s.Judge == "on" &&
		s.Engine == "http://ollama-cpu:11434" && s.Engine == s.JudgeEngine {
		s.Models = []string{judgerole.DefaultModel}
	}
	if s.Engine == s.JudgeEngine && !s.CPUJudgeOnly() {
		return nil, &Error{File: path, Key: "judge_engine", Line: lines["judge_engine"],
			Why: "the judge needs its own engine, not the miner's"}
	}
	return s, nil
}

func (s *Settings) set(k, v string, line int) error {
	fail := func(why string) *Error { return &Error{File: s.SourcePath, Line: line, Key: k, Why: why} }
	switch k {
	case "network":
		if !networkName.MatchString(v) {
			return fail("not a network name")
		}
		s.Network = v
	case "node":
		if v != "" {
			if e := nodeURL(v); e != nil {
				err := fail(e.Error())
				err.Err = e
				return err
			}
		}
		s.Node = v
	case "local_node":
		if v != "" {
			if e := localNodeURL(v); e != nil {
				return fail(e.Error())
			}
		}
		s.LocalNode = v
	case "engine", "judge_engine":
		if e := httpURL(v); e != nil {
			return fail(e.Error())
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
				return fail("not auto or a list of distinct model ids")
			}
			seen[id] = true
			s.Models = append(s.Models, id)
		}
	case "judge":
		if v != "off" && v != "on" && v != "auto" {
			return fail("not off, on or auto")
		}
		s.Judge = v
	case "owner", "wallet":
		field, validate := &s.Owner, OwnerAddressWhy
		if k == "wallet" {
			field, validate = &s.Wallet, PayoutAddressWhy
		}
		if v != "" {
			if why := validate(v); why != "" {
				return fail(why)
			}
		}
		*field = v
	case "stake_max":
		if v == "auto" {
			s.StakeAuto = true
			break
		}
		n, e := strconv.ParseUint(v, 10, 64)
		if e != nil || !digitsOnly(v) {
			return fail("not auto or a whole number of udndr")
		}
		s.StakeMax = n
	case "auto_stake":
		if v != "on" && v != "off" {
			return fail("not on or off")
		}
		s.AutoStake = v == "on"
	case "slot":
		n, e := strconv.Atoi(v)
		if e != nil || !digitsOnly(v) || n > 63 {
			return fail("not a card number from 0 to 63")
		}
		s.Slot = n
	case "alert_url":
		if v != "" {
			if e := httpURL(v); e != nil {
				return fail(e.Error())
			}
		}
		s.AlertURL = v
	case "app_listen":
		host, port, e := net.SplitHostPort(v)
		p, pe := strconv.Atoi(port)
		if e != nil || pe != nil || p < 1 || p > 65535 ||
			(host != "" && net.ParseIP(host) == nil && host != "localhost") {
			return fail("not host:port")
		}
		s.AppListen = v
	}
	return nil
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

// HideAlertURL keeps the destination in the sender and out of shared reports.
func (s *Setting) HideAlertURL() {
	if s.Key == "alert_url" && s.Value != "" {
		s.Value = "configured"
	}
}

// Effective lists every setting, sorted by key.
func (s *Settings) Effective() []Setting {
	out := make([]Setting, 0, len(s.effective))
	for k, v := range s.effective {
		entry := Setting{k, v, s.sources[k]}
		entry.HideAlertURL()
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Network pins the signing domain, service endpoints and node bootstrap data.
type Network struct {
	Name, ChainID, Node, Relay, CapacityURL, ConfigURL, HWReportURL, MinGasPrice string
	StateSyncRPC                                                                 []string
	AccountURL                                                                   string
	GenesisURL, GenesisSHA256                                                    string
	Seeds, PersistentPeers, Witnesses                                            []string
}

const MaxSeeds = 16

var (
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// seedPeer matches a CometBFT node ID and address.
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

// Keep trusted signers outside the directory containing the files they authenticate.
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

// LoadNetwork verifies the signature over the network name and file contents before trusting the chain id.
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
	// Validate the declared price before any transaction uses it.
	if n.MinGasPrice != "" {
		if _, e := chaincli.GasPrice("", n.MinGasPrice); e != nil {
			return nil, nil, &Error{File: path, Line: lines["min_gas_price"], Key: "min_gas_price", Why: e.Error()}
		}
	}
	if e := nodeURL(n.Node); e != nil {
		return nil, nil, &Error{File: path, Line: lines["node"], Key: "node", Why: e.Error(), Err: e}
	}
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
