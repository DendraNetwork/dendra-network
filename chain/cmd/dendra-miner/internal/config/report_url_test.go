package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// G107, R194: the network file names the hardware registry (hw_report_url), and the verbs a host reader execs
// take it from there.

func TestNetworkFileNamesTheHardwareRegistry(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, "net9.conf"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, dir, "net9")
	}
	write(sigDecl + "hw_report_url=https://hw.example.invalid/hw-report/\n")
	n, err := LoadNetwork(dir, "net9")
	if err != nil || n.HWReportURL != "https://hw.example.invalid/hw-report" {
		t.Fatalf("hw_report_url: %+v, %v", n, err)
	}
	write(sigDecl)
	if n, err = LoadNetwork(dir, "net9"); err != nil || n.HWReportURL != "" {
		t.Fatalf("no hw_report_url: %+v, %v", n, err)
	}
	for _, bad := range []string{"hw.example.invalid", "ftp://hw.example.invalid", "https://u@example.com"} {
		write(sigDecl + "hw_report_url=" + bad + "\n")
		if _, err := LoadNetwork(dir, "net9"); err == nil {
			t.Fatalf("accepted hw_report_url=%s", bad)
		}
	}
}

func TestNetworkEnvCarriesTheHardwareRegistry(t *testing.T) {
	conf, nets := fabricated(t, "network=net9\n", "net9", declared+"hw_report_url=https://hw.example.invalid/r\n")
	got, err := NetworkEnv(conf, nets, envOf(nil))
	if err != nil || got[HWReportURLEnv] != "https://hw.example.invalid/r" {
		t.Fatalf("got %v, %v", got, err)
	}
	got, err = NetworkEnv(conf, nets, envOf(map[string]string{HWReportURLEnv: "http://127.0.0.1:9/r"}))
	if _, set := got[HWReportURLEnv]; err != nil || set {
		t.Fatalf("an address already in the environment (a bench's double) is overridden: %v, %v", got, err)
	}
}
