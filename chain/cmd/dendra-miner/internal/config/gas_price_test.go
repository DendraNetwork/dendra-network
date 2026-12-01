package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// G51: the signed network file declares the minimum gas price the kit pays at (min_gas_price), with the
// node's grammar (chaincli.GasPrice). Absent, the key leaves the price undeclared, which chaincli refuses
// outside the running testnet; a malformed or zero value is refused at the reading of the file.
func TestNetworkFileDeclaresTheGasPrice(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, "net9.conf"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, dir, "net9")
	}
	write(sigDecl + "min_gas_price=0.0025udndr\n")
	n, err := LoadNetwork(dir, "net9")
	if err != nil || n.MinGasPrice != "0.0025udndr" {
		t.Fatalf("min_gas_price: %+v, %v", n, err)
	}
	write(sigDecl + "min_gas_price=\n")
	if n, err = LoadNetwork(dir, "net9"); err != nil || n.MinGasPrice != "" {
		t.Fatalf("empty min_gas_price: %+v, %v", n, err)
	}
	write(sigDecl)
	if n, err = LoadNetwork(dir, "net9"); err != nil || n.MinGasPrice != "" {
		t.Fatalf("no min_gas_price: %+v, %v", n, err)
	}
	for _, bad := range []string{"0udndr", "0.000udndr", "0.0025", "1stake", "-1udndr", "1e-3udndr", "0.0025udndr,1stake", ".5udndr"} {
		write(sigDecl + "min_gas_price=" + bad + "\n")
		if _, err := LoadNetwork(dir, "net9"); err == nil {
			t.Fatalf("accepted min_gas_price=%s", bad)
		}
	}
}

func TestNetworkEnvCarriesTheGasPrice(t *testing.T) {
	conf, nets := fabricated(t, "network=net9\n", "net9", declared+"min_gas_price=0.0025udndr\n")
	got, err := NetworkEnv(conf, nets, envOf(nil))
	if err != nil || got[chaincli.GasPriceEnv] != "0.0025udndr" {
		t.Fatalf("got %v, %v", got, err)
	}
	conf, nets = fabricated(t, "network=net9\n", "net9", declared)
	got, err = NetworkEnv(conf, nets, envOf(nil))
	if _, set := got[chaincli.GasPriceEnv]; err != nil || set {
		t.Fatalf("an undeclared price was set: %v, %v", got, err)
	}
}
