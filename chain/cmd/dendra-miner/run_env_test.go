package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
)

// G51: run's environment carries the minimum gas price its network file declares (min_gas_price), which the
// daemon's paying transactions read (chaincli.GasPrice, through chaincli.GasPriceEnv); without it the mainnet
// daemon refuses every paying message. A network file that declares none carries none: the running testnet.
func TestRunEnvironmentCarriesTheGasPrice(t *testing.T) {
	s, err := config.Parse("x.conf", []byte("network=net9\nmodels=m\n"))
	if err != nil {
		t.Fatal(err)
	}
	n := &config.Network{Name: "net9", ChainID: "dendra-9", Node: "tcp://n.invalid:26657", Relay: "https://r.invalid",
		MinGasPrice: "0.025udndr"}
	if got := legacyEnv(s, n)[chaincli.GasPriceEnv]; got != "0.025udndr" {
		t.Fatalf("%s = %q, want the network file's min_gas_price", chaincli.GasPriceEnv, got)
	}
	n.MinGasPrice = ""
	if _, set := legacyEnv(s, n)[chaincli.GasPriceEnv]; set {
		t.Fatalf("%s set for a network file that declares no price", chaincli.GasPriceEnv)
	}
}

// G107: run's environment carries the hardware registry its network file names (hw_report_url), which the
// hardware task reads (internal/hwsend, ReportURLEnv); a network file that names none carries none, and the
// hardware task then sends nothing.
func TestRunEnvironmentCarriesTheHardwareRegistry(t *testing.T) {
	s, err := config.Parse("x.conf", []byte("network=net9\nmodels=m\n"))
	if err != nil {
		t.Fatal(err)
	}
	n := &config.Network{Name: "net9", ChainID: "dendra-9", Node: "tcp://n.invalid:26657", Relay: "https://r.invalid",
		HWReportURL: "https://hw.invalid/hw-report"}
	if got := legacyEnv(s, n)[config.HWReportURLEnv]; got != "https://hw.invalid/hw-report" {
		t.Fatalf("%s = %q, want the network file's hw_report_url", config.HWReportURLEnv, got)
	}
	n.HWReportURL = ""
	if legacyEnv(s, n)[config.HWReportURLEnv] != "" {
		t.Fatalf("%s set for a network file that names no registry", config.HWReportURLEnv)
	}
}

func TestRunReportAddressesFromSignedNetwork(t *testing.T) {
	dir := t.TempDir()
	s, err := config.Parse("miner.conf", []byte("node=tcp://127.0.0.1:26657\n"))
	if err != nil {
		t.Fatal(err)
	}
	const declaration = "chain_id=dendra-bench\nnode=https://rpc.invalid/rpc\nrelay=https://relay.invalid\n"
	const hwURL = "https://hardware.invalid/hw-report"
	const capURL = "https://capacities.invalid/capacity"
	for _, tc := range []struct {
		fields, wantCapacity, wantHW string
	}{{"capacity_url=" + capURL + "\nhw_report_url=" + hwURL + "/\n", capURL, hwURL}, {"", "https://rpc.invalid/capacity", ""}} {
		if err := os.WriteFile(filepath.Join(dir, "bench.conf"), []byte(declaration+tc.fields), 0600); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, dir, "bench")
		n, err := config.LoadNetwork(dir, "bench")
		if err != nil {
			t.Fatal(err)
		}
		e := legacyEnv(s, n)
		u, why := capacity.RegistryURL(e)
		if u != tc.wantCapacity || hwsend.ReportURLOf(e) != tc.wantHW {
			t.Fatalf("report URLs = %q (%s), %q; want %q and %q", u, why, hwsend.ReportURLOf(e), tc.wantCapacity, tc.wantHW)
		}
	}
}
