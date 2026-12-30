package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// These variables carry the verified declaration to commands that read their network from the environment.
const (
	ChainIDEnv     = "DENDRA_CHAIN_ID"
	NodeEnv        = "DENDRA_NODE"
	RelayEnv       = "DENDRA_RELAY"
	CapacityURLEnv = "DENDRA_CAPACITY_URL"
	ConfigURLEnv   = "DENDRA_CONFIG_URL"
	HWReportURLEnv = "DENDRA_HW_REPORT_URL"
)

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
	// Apply the same transport checks to overrides as to the signed endpoints.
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
