package telemetry

import (
	"testing"
	"time"
)

func TestNodeDelayContract(t *testing.T) {
	for data, want := range map[string]bool{
		`{"hardware":{"node_why":"disk","cards_state":"unavailable"}}`:                                               true,
		`{"hardware":{"node_why":"/path","cards_state":"unavailable"}}`:                                              false,
		`{"metrics":[{"name":"node_eta","state":"measured","unit":"seconds","source":"rpc_comparison","value":70}]}`: true,
		`{"metrics":[{"name":"node_eta","state":"measured","unit":"seconds","source":"rpc_comparison","value":-1}]}`: false,
	} {
		if _, err := DecodePayload([]byte(data)); (err == nil) != want {
			t.Errorf("%s: %v", data, err)
		}
	}
}

func TestNodeDelayTravelsApart(t *testing.T) {
	sample := NodeProgress{Lag: "700", Age: "5", ETA: "?"}.Payload()
	if len(sample.Metrics) != 3 || sample.Metrics[0].Value == nil || *sample.Metrics[0].Value != 700 ||
		sample.Metrics[1].Value == nil || *sample.Metrics[1].Value != 5000 || sample.Metrics[2].State != "unavailable" {
		t.Fatalf("unexpected node readings: %+v", sample)
	}
	id := testIdentity()
	for _, tc := range []struct {
		role Role
		data Payload
		pass bool
	}{
		{Miner, Payload{Inventory: &Hardware{NodeWhy: "disk", CardsState: "unavailable"}}, true},
		{Node, sample, true},
		{Node, Payload{Metrics: []Metric{Measured("cpu_load", 3)}}, false},
		{Judge, Payload{Inventory: &Hardware{NodeWhy: "disabled", CardsState: "unavailable"}}, false},
	} {
		id.Role = tc.role
		if _, err := NewReport(testScope(), id, 1, Kind("node_sync"), time.Now(), 0, tc.data); (err == nil) != tc.pass {
			t.Errorf("%s: %v", tc.role, err)
		}
	}
}
