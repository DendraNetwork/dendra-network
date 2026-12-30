package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/internal/telemetry"
)

func TestSplitEngineHealth(t *testing.T) {
	for _, tc := range []struct {
		version, models string
		want            string
	}{
		{"", "[]", "<nil>"},
		{"v", "null", "<nil>"},
		{"v", "[]", "0"},
		{"v", `[{"name":"bench:latest"}]`, "1"},
		{"v", "[" + strings.Repeat(`{"name":"bench"},`, 64) + "{}]", "<nil>"},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/version":
				fmt.Fprintf(w, `{"version":%q}`, tc.version)
			case "/api/ps":
				if tc.version == "" {
					t.Error("listing before engine readiness")
				}
				fmt.Fprintf(w, `{"models":%s}`, tc.models)
			default:
				t.Error(r.URL.Path)
			}
		}))
		q := processProbe{endpoint: server.URL, model: "bench", samples: new(telemetry.Samples)}
		m := q.collect(context.Background(), telemetry.Health).Metrics
		server.Close()
		got := "<nil>"
		if m[1].Value != nil {
			got = fmt.Sprint(*m[1].Value)
		}
		if m[0].Name != "engine_ready" || m[1].Name != "model_ready" || got != tc.want {
			t.Fatalf("metrics %v, got %s, want %s", m, got, tc.want)
		}
	}
}
