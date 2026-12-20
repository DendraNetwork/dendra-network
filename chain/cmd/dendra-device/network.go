package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Discovery: the device is given nothing but the name of a network (or the address of its
// network-info file) and finds the rest in what the network publishes. The file is read over TLS
// only (a loopback address may use plain HTTP, for a chain run on the same machine), it is parsed,
// never executed, and the chain id it declares is compared with the one the node answers before
// anything is signed: a file that points at a node of another chain is refused.

// networkInfoURLs are the network-info files of the networks the client knows by name.
var networkInfoURLs = map[string]string{
	"mainnet": "https://api.dendranetwork.com/network-info.txt",
	"testnet": "https://testnet-api.dendranetwork.com/network-info.txt",
}

// maxInfoBytes bounds the network-info file: a real one is a few hundred bytes.
const maxInfoBytes = 64 * 1024

// infoValue is the character set of a published value (the miner kit and join.sh read the same set).
var infoValue = regexp.MustCompile(`^[A-Za-z0-9:/._@,-]+$`)

var reChainID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{2,49}$`)

// network is what the device needs of a network: where to read the chain, where the relay is, and
// the price the network publishes for a request.
type network struct {
	ChainID      string
	RESTBase     string // the node's REST, no trailing slash
	RelayBase    string // the relay, no trailing slash
	RequestPrice int64  // udndr the network publishes for a signed request; 0 when it publishes none
	InfoURL      string
}

// parseNetworkInfo reads the keys the device uses out of a network-info text: KEY=VALUE lines, one
// value per key. A key declared twice is a refusal (two values are two networks), a value outside
// the published character set is a refusal, and every other key is ignored.
func parseNetworkInfo(text string) (map[string]string, error) {
	want := map[string]bool{"CHAIN_ID": true, "DENDRA_NODE": true, "DENDRA_RELAY": true, "REQUEST_PRICE_UDNDR": true}
	out := map[string]string{}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r", ""), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || !want[k] || v == "" {
			continue
		}
		if !infoValue.MatchString(v) {
			return nil, fmt.Errorf("network-info: the value of %s has characters the file may not carry", k)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("network-info: %s is declared twice", k)
		}
		out[k] = v
	}
	return out, nil
}

// isLoopback says whether the host names this machine: the only place plain HTTP is accepted.
func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkBase validates the address of an endpoint: https, or http for a loopback host, a host, no
// credentials, no query. It returns the base without a trailing slash.
func checkBase(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("%q is not an address", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%q carries credentials, a query or a fragment", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopback(u.Hostname()) {
			return nil, fmt.Errorf("%q is plain HTTP: only this machine may be reached without TLS", raw)
		}
	default:
		return nil, fmt.Errorf("%q is not an https address", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

// restFromNode derives the REST base from the node address the network names. Behind the public
// front the node is `<origin>/rpc` and its REST is `<origin>/rest`; a node named by host and port
// serves its REST on the SDK's port 1317.
func restFromNode(node string) (string, error) {
	node = strings.TrimSpace(node)
	if strings.HasPrefix(node, "tcp://") {
		node = "http://" + strings.TrimPrefix(node, "tcp://")
	}
	if !strings.Contains(node, "://") {
		node = "https://" + node
	}
	u, err := checkBase(node)
	if err != nil {
		return "", err
	}
	if strings.HasSuffix(u.Path, "/rpc") {
		u.Path = strings.TrimSuffix(u.Path, "/rpc") + "/rest"
		return u.String(), nil
	}
	if u.Path != "" {
		return "", fmt.Errorf("the node %q has a path the client cannot derive a REST base from", node)
	}
	u.Host = net.JoinHostPort(u.Hostname(), "1317")
	return u.String(), nil
}

// resolveNetwork builds the network from a parsed file read at infoURL. A file that names a node
// and a relay is followed; one that names neither (the mainnet's) is read as served by the front
// that served it: `/rest` and `/relay` on the same origin.
func resolveNetwork(infoURL string, info map[string]string) (*network, error) {
	base, err := checkBase(infoURL)
	if err != nil {
		return nil, err
	}
	n := &network{InfoURL: infoURL, ChainID: info["CHAIN_ID"]}
	if !reChainID.MatchString(n.ChainID) {
		return nil, errors.New("network-info declares no usable CHAIN_ID")
	}
	node, relay := info["DENDRA_NODE"], info["DENDRA_RELAY"]
	switch {
	case node == "" && relay == "":
		origin := *base
		origin.Path = ""
		n.RESTBase = origin.String() + "/rest"
		n.RelayBase = origin.String() + "/relay"
	case node == "" || relay == "":
		return nil, errors.New("network-info names a node or a relay but not both")
	default:
		if n.RESTBase, err = restFromNode(node); err != nil {
			return nil, err
		}
		rb, err := checkBase(relay)
		if err != nil {
			return nil, err
		}
		n.RelayBase = rb.String()
	}
	if v := info["REQUEST_PRICE_UDNDR"]; v != "" {
		p, err := strconv.ParseInt(v, 10, 64)
		if err != nil || p <= 0 || v[0] == '0' || v[0] == '+' {
			return nil, errors.New("network-info: REQUEST_PRICE_UDNDR is not a positive whole number")
		}
		n.RequestPrice = p
	}
	return n, nil
}

// fetchBounded reads one GET body, at most limit bytes: a larger answer is a refusal, never a
// silent prefix.
func fetchBounded(ctx context.Context, c *http.Client, target string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d", target, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s answered more than %d bytes", target, limit)
	}
	return body, nil
}

// discover reads the network-info file and resolves the network; it does not trust the answer
// beyond that, the chain id is checked against the node by the caller.
func discover(ctx context.Context, c *http.Client, infoURL string) (*network, error) {
	if _, err := checkBase(infoURL); err != nil {
		return nil, err
	}
	body, err := fetchBounded(ctx, c, infoURL, maxInfoBytes)
	if err != nil {
		return nil, fmt.Errorf("network-info could not be read: %w", err)
	}
	info, err := parseNetworkInfo(string(body))
	if err != nil {
		return nil, err
	}
	return resolveNetwork(infoURL, info)
}

// infoURLFor is the address of the network-info file for a name (mainnet, testnet) or, when the
// operator gave an address, that address.
func infoURLFor(name, explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if name == "" {
		name = "mainnet"
	}
	u, ok := networkInfoURLs[name]
	if !ok {
		return "", fmt.Errorf("unknown network %q (mainnet, testnet, or --info-url)", name)
	}
	return u, nil
}
