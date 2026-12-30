package telemetry

import (
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strconv"
	"time"
)

// NodeProgress is the observation shared by the node, its observer and the miner.
type NodeProgress struct {
	At  int64  `json:"at"`
	Lag string `json:"lag_blocks"`
	Age string `json:"age_seconds"`
	ETA string `json:"eta_seconds"`
}

func ReadNodeProgress(path string, now time.Time) NodeProgress {
	var p NodeProgress
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &p) != nil || p.At <= 0 || p.At > now.Unix() || now.Unix()-p.At > 120 {
		return NodeProgress{Lag: "?", Age: "?", ETA: "?"}
	}
	for _, v := range []*string{&p.Lag, &p.Age, &p.ETA} {
		if _, err := strconv.ParseUint(*v, 10, 52); err != nil {
			*v = "?"
		}
	}
	return p
}

// NodeReason keeps local paths, drive names and RPC addresses out of reports.
func NodeReason(s string) string {
	switch s {
	case "disabled", "shared", "declaration", "memory", "disk":
		return s
	}
	return "?"
}

func (p NodeProgress) Payload() Payload {
	metric := func(name, value string, factor float64) Metric {
		n, err := strconv.ParseUint(value, 10, 52)
		if err != nil || float64(n)*factor > metricSpecs[name].max {
			return Unavailable(name)
		}
		return Measured(name, float64(n)*factor)
	}
	return Payload{Metrics: []Metric{metric("node_lag", p.Lag, 1), metric("head_age", p.Age, 1000), metric("node_eta", p.ETA, 1)}}
}

func (p Payload) nodeStatus(role Role) bool {
	if role == Miner {
		return p.Inventory != nil && p.Inventory.NodeWhy != "" && len(p.Metrics) == 0 &&
			reflect.DeepEqual(*p.Inventory, Hardware{NodeWhy: p.Inventory.NodeWhy, CardsState: "unavailable"})
	}
	for _, m := range p.Metrics {
		if m.State != "measured" && m.State != "unavailable" || m.Samples != 0 || m.Value != nil && math.Trunc(*m.Value) != *m.Value {
			return false
		}
	}
	return role == Node && p.Inventory == nil && len(p.Metrics) == 3 && p.Metrics[0].Name == "node_lag" && p.Metrics[1].Name == "head_age" && p.Metrics[2].Name == "node_eta"
}
