package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The environment names through which the readers that still read the environment take the network:
// chaincli.PinChainID reads ChainIDEnv, the chain readers NodeEnv, the self-test RelayEnv and the capacity
// sender CapacityURLEnv, the hardware sender HWReportURLEnv (internal/hwsend/hwsend.go::ReportURLEnv). Each port step that moves a reader to the settings removes its name here.
const (
	ChainIDEnv     = "DENDRA_CHAIN_ID"
	NodeEnv        = "DENDRA_NODE"
	RelayEnv       = "DENDRA_RELAY"
	CapacityURLEnv = "DENDRA_CAPACITY_URL"
	ConfigURLEnv   = "DENDRA_CONFIG_URL"
	HWReportURLEnv = "DENDRA_HW_REPORT_URL"
)

// NetworkEnv is the network of a verb started on its own (a host reader's `docker exec dendra-miner keys`,
// `selftest`, `judge`), read from the settings file at settingsPath and the declaration of the network it
// names under networkDir, so that no verb signs for a chain id taken from the environment alone (G3).
//
// Three answers:
//   - no settings file at settingsPath: nil and no error. Nothing is declared on this machine, and the
//     environment stays what it was: the benches drive the miner so, and chaincli.PinChainID still refuses a
//     chain id that nothing names;
//   - a settings file that does not parse, or a declaration that does not (an undeclared network, such as a
//     mainnet whose chain id is not filled in yet): the refusal, naming the file and the key;
//   - otherwise the values to set. A chain id already in the environment must be the declared one, or the
//     answer is a refusal: the declaration pins it, nothing else overrides it. Report destinations come from the declaration. The node and relay may be overridden,
//     with a loopback node treated as a local candidate alongside the public RPC.
func NetworkEnv(settingsPath, networkDir string, getenv func(string) string) (map[string]string, error) {
	r, err := ResolveVerbNetwork(settingsPath, networkDir, getenv)
	return r.Env, err
}

type VerbNetwork struct {
	Env           map[string]string
	Settings      *Settings
	Declaration   *Network
	LocalNode     string
	DeclaredRelay string
}

// CapacityEndpoint resolves the fallback against the signed RPC before applying any local node override.
func (n *Network) CapacityEndpoint() string {
	if n.CapacityURL != "" || n.Node == "" {
		return n.CapacityURL
	}
	u, err := url.Parse(n.Node)
	if err != nil || u.Host == "" {
		return ""
	}
	host := u.Host
	if port := u.Port(); port != "" {
		host = strings.TrimSuffix(host, ":"+port)
	}
	return (&url.URL{Scheme: "https", Host: host, Path: "/capacity"}).String()
}

func ResolveVerbNetwork(settingsPath, networkDir string, getenv func(string) string) (VerbNetwork, error) {
	if _, err := os.Stat(settingsPath); os.IsNotExist(err) {
		return VerbNetwork{}, nil
	}
	s, err := Load(settingsPath)
	if err != nil {
		return VerbNetwork{}, err
	}
	n, err := LoadNetwork(networkDir, s.Network)
	if err != nil {
		return VerbNetwork{}, err
	}
	if have := getenv(ChainIDEnv); have != "" && have != n.ChainID {
		return VerbNetwork{}, &Error{File: settingsPath, Key: "network", Why: fmt.Sprintf(
			"the environment's %s %q is not the chain id %q that network %q declares", ChainIDEnv, have, n.ChainID, n.Name)}
	}
	node, local := s.Nodes(n)
	out := map[string]string{ChainIDEnv: n.ChainID}
	if have := getenv(NodeEnv); have != "" && have != node {
		if have == local {
			out[NodeEnv] = node
		} else {
			local = ""
		}
	}
	for _, kv := range []struct{ name, value string }{
		{NodeEnv, node}, {RelayEnv, n.Relay}, {CapacityURLEnv, n.CapacityEndpoint()}, {ConfigURLEnv, n.ConfigURL},
		{HWReportURLEnv, n.HWReportURL}, {chaincli.GasPriceEnv, n.MinGasPrice},
	} {
		if kv.name == CapacityURLEnv || kv.name == HWReportURLEnv {
			if kv.value != "" || getenv(kv.name) != "" {
				out[kv.name] = kv.value
			}
		} else if kv.value != "" && getenv(kv.name) == "" {
			out[kv.name] = kv.value
		}
	}
	// The values the verb will read, the environment's included, are held to the transport rule (G76): the
	// declaration's are already, and a value the environment kept (a bench's double, an override) is held here.
	for _, name := range []string{NodeEnv, RelayEnv, CapacityURLEnv, HWReportURLEnv} {
		v, ok := out[name]
		if !ok {
			v = getenv(name)
		}
		if v == "" {
			continue
		}
		if err := wire.CheckTransport(v); err != nil {
			return VerbNetwork{}, &Error{File: settingsPath, Key: name, Why: "the environment's " + name + ": " + err.Error(), Err: err}
		}
	}
	return VerbNetwork{Env: out, Settings: s, Declaration: n, LocalNode: local, DeclaredRelay: n.Relay}, nil
}
