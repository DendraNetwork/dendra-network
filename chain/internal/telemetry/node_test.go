package telemetry

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNodeCatchupAndReferenceFailure(t *testing.T) {
	now := time.Now().UTC()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			fmt.Fprintf(w, `{"result":{"node_info":{"network":"dendra","version":"0.38","moniker":"must-not-leak"},"sync_info":{"latest_block_height":"9","latest_block_time":%q,"catching_up":true}}}`, now.Add(-time.Second).Format(time.RFC3339Nano))
		case "/net_info":
			fmt.Fprint(w, `{"result":{"peers":[{"is_outbound":true},{"is_outbound":false}]}}`)
		case "/block":
			fmt.Fprintf(w, `{"result":{"block":{"header":{"chain_id":"dendra","height":"8","time":%q}}}}`, now.Add(-3*time.Second).Format(time.RFC3339Nano))
		default:
			http.NotFound(w, r)
		}
	}))
	defer node.Close()
	ref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"12","latest_block_time":%q,"catching_up":false}}}`, now.Format(time.RFC3339Nano))
	}))
	observer := NodeReader{Scope: testScope(), Local: node.URL, Reference: ref.URL}
	sample := func() map[string]Metric {
		out := map[string]Metric{}
		for _, m := range observer.Read(context.Background(), now).Metrics {
			out[m.Name] = m
		}
		return out
	}
	got := sample()
	for key, value := range map[string]float64{"height": 9, "node_lag": 3, "catching_up": 1, "peer_in": 1, "peer_out": 1, "block_interval": 2000} {
		if got[key].Value == nil || *got[key].Value != value {
			t.Errorf("%s = %+v, want %g", key, got[key], value)
		}
	}
	ref.Close()
	if got = sample(); got["node_lag"].State != "unavailable" || got["height"].State != "measured" {
		t.Fatalf("reference failure lost local state: %v", got)
	}
	node.Close()
	if got = sample(); got["height"].State != "unavailable" || !strings.EqualFold(got["node_lag"].State, "unavailable") {
		t.Fatalf("local failure reused a stale height: %v", got)
	}
}

func TestPeerPortRequiresEvidence(t *testing.T) {
	for _, tc := range []struct {
		peers, state string
		value        float64
	}{
		{`{"listening":true,"peers":[{"is_outbound":false}]}`, "measured", 1},
		{`{"listening":false,"peers":[]}`, "measured", 0},
		{`{"listening":true,"peers":[{"is_outbound":true}]}`, "unavailable", 0},
	} {
		node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/status" {
				fmt.Fprintf(w, `{"result":{"node_info":{"network":"dendra"},"sync_info":{"latest_block_height":"1","latest_block_time":%q,"catching_up":false}}}`, time.Now().Format(time.RFC3339))
				return
			}
			fmt.Fprintf(w, `{"result":%s}`, tc.peers)
		}))
		reader := NodeReader{Scope: testScope(), Local: node.URL}
		found := false
		for _, m := range reader.Read(context.Background(), time.Now()).Metrics {
			if m.Name == "p2p_reachable" {
				found = true
				if m.State != tc.state || (m.Value != nil && *m.Value != tc.value) {
					t.Fatal(m)
				}
			}
		}
		node.Close()
		if !found {
			t.Fatal("missing peer port observation")
		}
	}
}

func TestNodeApplicationVersionWithoutREST(t *testing.T) {
	now := time.Now().UTC()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			fmt.Fprintf(w, `{"result":{"node_info":{"network":"version-test","version":"0.38"},"sync_info":{"latest_block_height":"9","latest_block_time":%q,"catching_up":false}}}`, now.Format(time.RFC3339Nano))
		case "/abci_info":
			fmt.Fprint(w, `{"result":{"response":{"version":"1.0.2"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer node.Close()
	n := NodeReader{Scope: Scope{Network: "version-test"}, Local: node.URL, REST: node.URL}
	var h Hardware
	n.Versions(context.Background(), &h)
	if h.Process != "1.0.2" || h.Consensus != "0.38" {
		t.Fatalf("local software versions: %+v", h)
	}
	n.Scope.Network = "other"
	h = Hardware{}
	n.Versions(context.Background(), &h)
	if h.Process != "" || h.Consensus != "" {
		t.Fatal("an unrelated node supplied versions")
	}
}
