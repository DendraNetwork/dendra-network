package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fleetTransport func(*http.Request) (*http.Response, error)

func (f fleetTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestFleetOlderCollector(t *testing.T) {
	q, err := OpenQueue(t.TempDir(), Miner)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	a := Agent{Queue: q, Endpoint: "https://fixture.invalid", Scope: Scope{Network: "test", Genesis: strings.Repeat("a", 64)}}
	now := time.Now().Truncate(time.Second)
	for _, k := range []Kind{Inventory, Health, Heartbeat} {
		var p Payload
		switch k {
		case Inventory:
			p.Inventory = &Hardware{CardsState: "measured", Rig: strings.Repeat("a", 32), Slot: "2"}
		case Health:
			p.Metrics = []Metric{Measured("model_ready", 0), Measured("engine_ready", 1), Measured("rpc_latency", 1)}
		}
		if _, err = q.Append(a.Scope, k, now, map[Kind]time.Duration{Health: time.Hour}[k], p); err != nil {
			t.Fatal(err)
		}
	}
	var got []Kind
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	http.DefaultTransport = fleetTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		var r Report
		if json.NewDecoder(req.Body).Decode(&r) != nil || !r.Verify(q.PublicKey()) || r.Measured != now.Unix() {
			t.Fatal("invalid retry")
		}
		p, err := r.Payload()
		if err != nil {
			t.Fatal(err)
		}
		reject := p.Inventory != nil && (p.Inventory.Slot != "" || p.Inventory.Rig != "")
		for _, m := range p.Metrics {
			if m.Name == "model_ready" {
				reject = true
			}
		}
		if r.Kind == Health && r.Window != 3600 {
			t.Error("wrong time window")
		}
		if reject {
			w.WriteHeader(400)
		} else {
			for _, m := range p.Metrics {
				if m.Name == "engine_ready" && m.Value != nil && *m.Value == 1 {
					t.Error("missing model reported ready")
				}
			}
			got = append(got, r.Kind)
			fmt.Fprintf(w, `{"ack":"%x"}`, r.Fingerprint())
		}
		return w.Result(), nil
	})
	if err = a.Deliver(context.Background()); err != nil || fmt.Sprint(got) != "[inventory health heartbeat]" {
		t.Fatal(err, got)
	}
}

func TestSlotAndRigNames(t *testing.T) {
	for name, want := range map[string]bool{"": true, "0": true, "63": true, "64": false, "00": false, "-1": false, "g1": false, "1 ": false} {
		h := BasicHardware("/")
		h.Slot = name
		if h.valid() != want {
			t.Errorf("slot %q accepted: %v", name, !want)
		}
	}
	for name, want := range map[string]bool{strings.Repeat("a", 32): true, "my-computer": false, strings.Repeat("a", 31): false} {
		h := BasicHardware("/")
		h.Rig = name
		if h.valid() != want {
			t.Errorf("machine name %q accepted: %v", name, !want)
		}
	}
}
