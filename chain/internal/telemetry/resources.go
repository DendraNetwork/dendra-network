package telemetry

import (
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// Each producer atomically replaces a small numeric file in its own volume.
// Resource readers have no access to the chain home or to the Docker socket.
func usageMetric(path, name string, now time.Time, divisor float64) Metric {
	unknown := Unavailable(name)
	file, err := os.Open(path)
	if err != nil {
		return unknown
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 100 {
		return unknown
	}
	age := now.Sub(st.ModTime())
	maxAge := 15 * time.Minute
	if name == "node_disk_used" {
		maxAge = 45 * time.Minute
	}
	if age < -ClockSkew || age > maxAge {
		return State(name, "stale")
	}
	data, err := io.ReadAll(io.LimitReader(file, 101))
	if err != nil {
		return unknown
	}
	f := strings.Fields(string(data))
	n, index := 1, 0
	if name != "node_disk_used" {
		n = 2
	}
	if name == "judge_ram_used" {
		index = 1
	}
	if len(f) != n {
		return unknown
	}
	v, err := strconv.ParseUint(f[index], 10, 53)
	if err != nil {
		return unknown
	}
	result := Measured(name, float64(v)/divisor)
	if !result.valid() {
		return unknown
	}
	return result
}

func JudgeResources(path string, now time.Time) []Metric {
	return []Metric{usageMetric(path, "judge_ram_used", now, 1<<20), usageMetric(path, "judge_cpu_seconds", now, 1e6)}
}
