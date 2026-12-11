package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// The capacity registry counts a judge only when its report says judge_backend "cpu"
// (services/capacity_server.py::present_hardware). The Go kit's inventory never carried the field, so no
// CPU judge was counted on the explorer or by the Discord bot (audit of the judges, kit.md section 3). The value is
// deploy/hw_probe.sh's JUDGE_BACKEND: "cpu" when the machine reaches the CPU judge's gate, "none" otherwise.
func TestCapacityInventoryNamesTheCPUJudge(t *testing.T) {
	t.Setenv("DENDRA_MOE_CPU_MIN_RAM_MB", "")
	t.Setenv("DENDRA_MOE_CPU_MODEL", "")
	t.Setenv("DENDRA_JUDGE_ALLOWLIST", "")
	big, small := int64(64000), int64(16000)
	for _, c := range []struct {
		name string
		h    *telemetry.Hardware
		want string
	}{
		{"enough RAM", &telemetry.Hardware{RAM: &big, CardsState: "unavailable"}, "cpu"},
		{"too little RAM", &telemetry.Hardware{RAM: &small, CardsState: "unavailable"}, "none"},
		{"RAM unread", &telemetry.Hardware{CardsState: "unavailable"}, "none"},
		{"no snapshot", nil, "none"},
	} {
		dir := t.TempDir()
		if err := writeCapacityInventory(dir, "machine", "model", c.h); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, capacity.InventoryName))
		var inv map[string]any
		if err != nil || json.Unmarshal(raw, &inv) != nil {
			t.Fatalf("%s: inventory unreadable: %v", c.name, err)
		}
		if inv["judge_backend"] != c.want {
			t.Errorf("%s: judge_backend %v, want %q", c.name, inv["judge_backend"], c.want)
		}
	}
}

// The server side of the contract, read from the shipped server: the field is kept at ingest (8 characters) and a
// judge counts when its role is active and its backend is "cpu".
// The private tree keeps the server under services; the public mirror ships it under services/. One of the two
// must be there: a tree that holds neither fails.
func TestCapacityServerReadsJudgeBackend(t *testing.T) {
	var b []byte
	var err error
	for _, dir := range [][]string{{"prototype", "mode-a"}, {"services"}} {
		p := filepath.Join(append(append([]string{"..", "..", ".."}, dir...), "capacity_server.py")...)
		if b, err = os.ReadFile(p); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, line := range []string{`"judge_backend": s("judge_backend", 8),`, `if row["judge_role"] == "active" and row["judge_backend"] == "cpu":`} {
		if !strings.Contains(src, line) {
			t.Fatalf("capacity_server.py no longer holds %q: the kit's judge_backend must follow it", line)
		}
	}
}
