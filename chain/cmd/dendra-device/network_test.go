package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestParseNetworkInfoReadsOnlyWhatTheDeviceUses(t *testing.T) {
	got, err := parseNetworkInfo("# c\nCHAIN_ID=dendra\r\nKIT_VERSION=8\nREQUEST_PRICE_UDNDR=1000\nSEEDS=a@b:1\n\nDENDRA_NODE=\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["CHAIN_ID"] != "dendra" || got["REQUEST_PRICE_UDNDR"] != "1000" {
		t.Fatalf("got %v", got)
	}
}

func TestParseNetworkInfoRefusesTwoValuesAndForeignCharacters(t *testing.T) {
	if _, err := parseNetworkInfo("CHAIN_ID=a\nCHAIN_ID=b\n"); err == nil {
		t.Fatal("a key declared twice was accepted")
	}
	for _, bad := range []string{"CHAIN_ID=dendra;rm", "DENDRA_NODE=https://x y", "DENDRA_RELAY=$(id)"} {
		if _, err := parseNetworkInfo(bad + "\n"); err == nil {
			t.Fatalf("%q was accepted", bad)
		}
	}
}

func TestResolveNetwork(t *testing.T) {
	// A file that names no node and no relay is read as served by its front.
	n, err := resolveNetwork("https://api.example.org/network-info.txt", map[string]string{"CHAIN_ID": "dendra", "REQUEST_PRICE_UDNDR": "1000"})
	if err != nil || n.RESTBase != "https://api.example.org/rest" || n.RelayBase != "https://api.example.org/relay" || n.RequestPrice != 1000 {
		t.Fatalf("front: %+v %v", n, err)
	}
	// A file that names them is followed.
	n, err = resolveNetwork("https://x.example.org/network-info.txt", map[string]string{
		"CHAIN_ID": "dendra-testnet", "DENDRA_NODE": "https://n.example.org/rpc", "DENDRA_RELAY": "https://r.example.org/relay"})
	if err != nil || n.RESTBase != "https://n.example.org/rest" || n.RelayBase != "https://r.example.org/relay" {
		t.Fatalf("named: %+v %v", n, err)
	}
	n, err = resolveNetwork("https://x.example.org/network-info.txt", map[string]string{
		"CHAIN_ID": "dendra-testnet", "DENDRA_NODE": "tcp://127.0.0.1:26657", "DENDRA_RELAY": "http://127.0.0.1:8645"})
	if err != nil || n.RESTBase != "http://127.0.0.1:1317" {
		t.Fatalf("host:port: %+v %v", n, err)
	}
}

// A node named by a bare host and port would carry the signed transactions over plain HTTP.
func TestResolveNetworkRefusesPlainHTTPToAnotherMachine(t *testing.T) {
	for _, node := range []string{"tcp://node.example.org:26657", "http://node.example.org/rpc"} {
		_, err := resolveNetwork("https://x.example.org/network-info.txt", map[string]string{
			"CHAIN_ID": "dendra", "DENDRA_NODE": node, "DENDRA_RELAY": "https://r.example.org"})
		if err == nil {
			t.Errorf("node %q: plain HTTP to another machine was accepted", node)
		}
	}
	if _, err := resolveNetwork("https://x.example.org/n", map[string]string{"CHAIN_ID": "dendra", "DENDRA_RELAY": "http://127.0.0.1:8645"}); err == nil {
		t.Error("a relay without a node was accepted")
	}
	if _, err := resolveNetwork("https://x.example.org/n", map[string]string{"CHAIN_ID": "dendra", "DENDRA_NODE": "http://127.0.0.1:26657", "DENDRA_RELAY": "http://127.0.0.1:8645"}); err != nil {
		t.Errorf("a loopback chain was refused: %v", err)
	}
	if _, err := checkBase("http://evil.example.org/network-info.txt"); err == nil {
		t.Error("a network-info file over plain HTTP was accepted")
	}
	if _, err := checkBase((&url.URL{Scheme: "https", User: url.UserPassword("user", "pw"), Host: "x.example.org", Path: "/"}).String()); err == nil {
		t.Error("credentials in an address were accepted")
	}
}

func TestResolveNetworkRefusesABadChainIDAndPrice(t *testing.T) {
	for _, info := range []map[string]string{
		{}, {"CHAIN_ID": "X"}, {"CHAIN_ID": "dendra", "REQUEST_PRICE_UDNDR": "0"},
		{"CHAIN_ID": "dendra", "REQUEST_PRICE_UDNDR": "-5"}, {"CHAIN_ID": "dendra", "REQUEST_PRICE_UDNDR": "1e3"},
	} {
		if _, err := resolveNetwork("https://x.example.org/n", info); err == nil {
			t.Errorf("%v was accepted", info)
		}
	}
}

func TestInfoURLFor(t *testing.T) {
	for name, want := range networkInfoURLs {
		if got, err := infoURLFor(name, ""); err != nil || got != want || !strings.HasPrefix(got, "https://") {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	if got, _ := infoURLFor("", ""); got != networkInfoURLs["mainnet"] {
		t.Errorf("default %q", got)
	}
	if _, err := infoURLFor("nowhere", ""); err == nil {
		t.Error("an unknown network name was accepted")
	}
}

// The file is bounded and a redirect is not followed: an address the network named is the address asked.
func TestDiscoverBoundsTheFileAndRefusesRedirects(t *testing.T) {
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("# filler line\n", 10000)))
	}))
	defer big.Close()
	if _, err := discover(context.Background(), newHTTPClient(), big.URL+"/network-info.txt"); err == nil {
		t.Error("an oversized network-info file was read")
	}
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://elsewhere.invalid/network-info.txt", http.StatusFound)
	}))
	defer redir.Close()
	if _, err := discover(context.Background(), newHTTPClient(), redir.URL+"/network-info.txt"); err == nil {
		t.Error("a redirect was followed")
	}
}
