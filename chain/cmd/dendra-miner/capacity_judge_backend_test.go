package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/capacity"
	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

// The registry counts a CPU judge only when judge_backend is "cpu". Missing hardware cannot establish eligibility.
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
