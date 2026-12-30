package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

func TestFleetHealth(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	now := time.Now().UTC()
	head := fmt.Sprintf(`{"node_info":{"network":"expected"},"sync_info":{"latest_block_height":"9","catching_up":false,"latest_block_time":%q}}`, now.Format(time.RFC3339))
	for _, tc := range []struct {
		name, result, models string
		valid                bool
	}{
		{"null", "null", "[]", false}, {"wrong", strings.Replace(head, "expected", "other", 1), "[]", false},
		{"empty", "{}", "[]", false}, {"stale", strings.Replace(head, now.Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), 1), "[]", false},
		{"syncing", strings.Replace(head, "false", "true", 1), "[]", false},
		{"future", strings.Replace(head, now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339), 1), "[]", false},
		{"zero", strings.Replace(head, `"9"`, `"0"`, 1), "[]", false}, {"loading", head, "[]", true},
		{"other", head, `[{"name":"other"}]`, true}, {"ready", head, `[{"name":"work:1"}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			http.DefaultTransport = healthTransport(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch r.URL.Path {
				case "/status":
					fmt.Fprintf(w, `{"result":%s}`, tc.result)
				case "/api/version":
					fmt.Fprint(w, `{"version":"1"}`)
				case "/api/ps":
					fmt.Fprintf(w, `{"models":%s}`, tc.models)
				default:
					t.Fatal(r.URL)
				}
				return w.Result(), nil
			})
			q := processProbe{model: "work:1", endpoint: "http://engine", chainID: "expected", chainRPC: "http://node", samples: new(telemetry.Samples)}
			p := q.collect(context.Background(), telemetry.Health)
			m := map[string]telemetry.Metric{}
			for _, v := range p.Metrics {
				m[v.Name] = v
			}
			if (m["rpc_latency"].Value != nil) != tc.valid {
				t.Errorf("RPC: %v", m)
			}
			if v := m["model_ready"].Value; v == nil || (*v == 1) != (tc.name == "ready") {
				t.Errorf("resident: %v", m)
			}
			for _, bad := range []string{"null", "wrong", "stale"} {
				if tc.name == bad && m["rpc_"+bad].Value == nil {
					t.Errorf("missing reason %s", bad)
				}
			}
			raw, _ := json.Marshal(p)
			if _, err := telemetry.DecodePayload(raw); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestFleetSharedRig(t *testing.T) {
	id := strings.Repeat("a", 32)
	t.Setenv("DENDRA_RIG_ID", id)
	t.Setenv("DENDRA_HW_DIR", t.TempDir())
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = healthTransport(func(*http.Request) (*http.Response, error) { return nil, fmt.Errorf("offline") })
	first := ""
	for _, label := range []string{"g0", "g2", "g0"} {
		t.Setenv("DENDRA_CARD_LABEL", label)
		p := processProbe{samples: new(telemetry.Samples)}.collect(context.Background(), telemetry.Inventory)
		raw, _ := json.Marshal(p)
		if _, err := telemetry.DecodePayload(raw); err != nil {
			t.Fatal(err)
		}
		var row struct {
			Hardware struct {
				Rig  string `json:"rig_id"`
				Slot string `json:"slot"`
			}
		}
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		if row.Hardware.Rig != id || row.Hardware.Slot != label[1:] || first != "" && first != row.Hardware.Rig {
			t.Fatalf("shared settings: %+v", row)
		}
		first = row.Hardware.Rig
	}
	t.Setenv("DENDRA_RIG_ID", "unavailable")
	p := processProbe{samples: new(telemetry.Samples)}.collect(context.Background(), telemetry.Inventory)
	if p.Inventory.Rig != "" || p.Inventory.Slot != "0" {
		t.Errorf("invented a rig or lost g0: %+v", p.Inventory)
	}
}

func TestFleetSelftestCoverage(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	var list []map[string]string
	for i := 1; i <= 9; i++ {
		list = append(list, map[string]string{"id": fmt.Sprint("C", i), "state": "ok"})
	}
	for _, tc := range []struct {
		name string
		age  time.Duration
		ok   bool
	}{{"all", 0, true}, {"missing", 0, false}, {"duplicate", 0, false}, {"late", 71 * time.Minute, false}, {"future", -time.Second, false}} {
		checks := append([]map[string]string(nil), list...)
		switch tc.name {
		case "missing":
			checks = checks[:8]
		case "duplicate":
			checks[8] = checks[0]
		}
		doc := map[string]any{"generated_epoch": now.Add(-tc.age).Unix(), "summary": map[string]int{"ok": 9, "ko": 0, "unmeasured": 0, "checks": 9}, "checks": checks}
		file := t.TempDir() + "/test"
		if err := writeTelemetryJSON(file, doc); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range healthCounts(file, now) {
			if m.Name == "selftest_at" && m.Value != nil {
				found = true
			}
		}
		if found != tc.ok {
			t.Errorf("%s: complete=%v", tc.name, found)
		}
	}
}
