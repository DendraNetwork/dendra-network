package telemetry

import (
	"io"
	"os"
	"path/filepath"
	"time"
)

const SnapshotFile = "telemetry-hardware.json"

func ReadSnapshot(dir string, now time.Time) Payload {
	path := filepath.Join(dir, SnapshotFile)
	file, err := os.Open(path)
	if err != nil {
		return Payload{}
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil {
		return Payload{}
	}
	if !fi.Mode().IsRegular() || fi.Size() > MaxSnapshot {
		return Payload{}
	}
	raw, err := io.ReadAll(io.LimitReader(file, MaxSnapshot+1))
	if err != nil {
		return Payload{}
	}
	p, err := DecodeSnapshot(raw)
	if err != nil || p.Inventory == nil {
		return Payload{}
	}
	age := now.Sub(fi.ModTime())
	if age < -ClockSkew || age > 15*time.Minute {
		p.Inventory = &Hardware{CardsState: "stale", Details: UnknownReadings("hardware")}
		for i, m := range p.Metrics {
			if m.Card != nil {
				continue
			}
			p.Metrics[i] = State(m.Name, "stale")
		}
		p.Metrics = dropCardMetrics(p.Metrics)
	}
	return p
}

func dropCardMetrics(m []Metric) []Metric {
	out := m[:0]
	for _, v := range m {
		if v.Card == nil {
			out = append(out, v)
		}
	}
	return out
}
