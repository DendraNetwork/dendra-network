//go:build linux

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
)

func TestKitReportPrivacy(t *testing.T) {
	const dest = "https://example.invalid/private-channel"
	s, err := config.Parse("miner.conf", []byte("alert_url="+dest+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	b := status.NewBoard()
	if err = b.Set("settings", s.Effective()); err != nil {
		t.Fatal(err)
	}
	d, err := b.Document(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "status")
	if err = status.Write(p, d); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil || strings.Contains(string(raw), "private-channel") || s.AlertURL != dest {
		t.Error("the file must hide the channel and the sender must keep it")
	}
	d.Blocks["settings"], _ = json.Marshal([]config.Setting{{Key: "alert_url", Value: dest}, {Key: "slot", Value: "1"}})
	if err = status.Write(p, d); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--file", p}, {"--file", p, "--json"}} {
		got := captureMinerStdout(t, statusCLI, args)
		if strings.Contains(got, "private-channel") || !strings.Contains(got, "slot") {
			t.Error("an older report must hide the alert address and keep other settings")
		}
	}
}

func TestKitUnknownBlock(t *testing.T) {
	b := status.NewBoard()
	f, err := os.CreateTemp(t.TempDir(), "errors")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = old }()
	_ = b.Set("missing-one", nil)
	_ = b.SetField("missing-two", "message", "")
	raw, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"missing-one", "missing-two"} {
		if !strings.Contains(string(raw), name) || !strings.Contains(string(raw), "registered") || !strings.Contains(string(raw), "report") {
			t.Errorf("no actionable diagnostic for %s: %s", name, raw)
		}
	}
}
