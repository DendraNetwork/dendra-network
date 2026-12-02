package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// G33: config_url names the network-info file the kit floor is read from (kit.StatusOf) and the consensus
// epoch the installer will not go below (deploy/mainnet-miner/install.sh). Over plain http whoever sits on the
// path answers both, so the declaration takes https only there, written in lowercase as the installer and
// deploy/networks/declaration.sh match it.
func TestNetworkFileConfigURLIsHTTPSOnly(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, "net9.conf"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, dir, "net9")
	}
	write(sigDecl + "config_url=https://info.example.invalid/network-info.txt\n")
	if n, err := LoadNetwork(dir, "net9"); err != nil || n.ConfigURL != "https://info.example.invalid/network-info.txt" {
		t.Fatalf("an https config_url: %+v, %v", n, err)
	}
	write(sigDecl)
	if n, err := LoadNetwork(dir, "net9"); err != nil || n.ConfigURL != "" {
		t.Fatalf("no config_url: %+v, %v", n, err)
	}
	for _, bad := range []string{"http://info.example.invalid/network-info.txt", "HTTPS://info.example.invalid/x",
		"Https://info.example.invalid/x", "ftp://info.example.invalid", "info.example.invalid", "https://u@example.com",
		"https://"} {
		write(sigDecl + "config_url=" + bad + "\n")
		_, err := LoadNetwork(dir, "net9")
		var e *Error
		if !errors.As(err, &e) || e.Key != "config_url" {
			t.Fatalf("config_url=%s: %v, want a refusal naming config_url", bad, err)
		}
	}
}
