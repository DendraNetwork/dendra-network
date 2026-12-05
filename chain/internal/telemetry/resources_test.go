package telemetry

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRoleResourceReadings(t *testing.T) {
	file := filepath.Join(t.TempDir(), "usage")
	read := func(key string, factor float64) Metric { return usageMetric(file, key, time.Now(), factor) }
	if got := read("judge_ram_used", 1<<20); got.Value != nil {
		t.Fatal(got)
	}
	os.WriteFile(file, []byte("4000000 3145728\n"), 0600)
	for k, w := range map[string]float64{"judge_cpu_seconds": 4, "judge_ram_used": 3} {
		factor := float64(1e6)
		if k == "judge_ram_used" {
			factor = 1 << 20
		}
		if got := read(k, factor); got.Value == nil || *got.Value != w {
			t.Fatalf("%s: %+v", k, got)
		}
	}
	os.WriteFile(file, []byte("8192\n"), 0600)
	if got := read("node_disk_used", 1024); got.Value == nil || *got.Value != 8 {
		t.Fatal(got)
	}
	past := time.Now().Add(-time.Hour)
	os.Chtimes(file, past, past)
	if got := read("node_disk_used", 1024); got.Value != nil {
		t.Fatal("stale disk observation")
	}
}
