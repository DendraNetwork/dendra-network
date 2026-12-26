package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type statsReading struct {
	Since   string                   `json:"since"`
	Methods map[string]methodReading `json:"methods"`
	Refused map[string]uint64        `json:"refused"`
	Held    int64                    `json:"held_bytes"`
}

type methodReading struct {
	Requests     uint64  `json:"requests"`
	Forwards     uint64  `json:"forwards"`
	OK           uint64  `json:"2xx"`
	ClientErrors uint64  `json:"4xx"`
	ServerErrors uint64  `json:"5xx"`
	NodeFailures uint64  `json:"node_failures"`
	ClientGone   uint64  `json:"client_gone"`
	TotalMS      float64 `json:"total_ms"`
	MaxMS        float64 `json:"max_ms"`
	Bytes        uint64  `json:"bytes"`
}

func statsCall(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w
}

func readStats(t *testing.T, g *gate) statsReading {
	t.Helper()
	w := statsCall(http.HandlerFunc(g.proofRPC), "GET", "/gate-stats", "")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("private stats returned %d, type %q: %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
	var stats statsReading
	if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
		t.Fatal(err)
	}
	return stats
}

func statsNode(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestGateStatsByMethod(t *testing.T) {
	g := newGate("http://node")
	g.client.Transport = proofTransport(func(r *http.Request) (*http.Response, error) {
		return statsNode(200, r.Method), nil
	})
	statsCall(g, "GET", "/status?height=2", "")
	statsCall(g, "POST", "/", `{"jsonrpc":"2.0","method":"status","id":1}`)
	statsCall(g, "POST", "/", `{"jsonrpc":"2.0","method":"abci_query","id":2}`)
	statsCall(http.HandlerFunc(g.proofRPC), "GET", "/status", "")
	got := readStats(t, g).Methods
	if status := got["status"]; status.Requests != 2 || status.Forwards != 2 || status.OK != 2 || status.Bytes != 7 {
		t.Errorf("status: %+v", status)
	}
	if query := got["abci_query"]; query.Requests != 1 || query.Forwards != 1 || query.OK != 1 || query.Bytes != 4 {
		t.Errorf("abci_query: %+v", query)
	}
}

func TestGateStatsBatch(t *testing.T) {
	g := newGate("http://node")
	g.client.Transport = proofTransport(func(*http.Request) (*http.Response, error) {
		return statsNode(200, "[]"), nil
	})
	statsCall(g, "POST", "/", `[{"method":"status"},{"method":"tx"},{"method":"status"}]`)
	statsCall(g, "POST", "/", `[{"method":"block"}]`)
	statsCall(g, "POST", "/", `[{"method":"header"},{"method":"nope"}]`)
	got := readStats(t, g).Methods
	for name, requests := range map[string]uint64{"status": 2, "tx": 1, "block": 1, "header": 0} {
		if got[name] != (methodReading{Requests: requests}) {
			t.Errorf("%s: %+v", name, got[name])
		}
	}
	if batch := got["batch"]; batch.Requests != 0 || batch.Forwards != 2 || batch.OK != 2 ||
		batch.Bytes != 4 || batch.MaxMS <= 0 || batch.TotalMS <= batch.MaxMS {
		t.Errorf("batch: %+v", batch)
	}
}

func TestGateStatsRefused(t *testing.T) {
	g := newGate("http://node")
	for _, c := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/random_name", "", 403},
		{"POST", "/", `{"method":"another_name"}`, 403},
		{"POST", "/", `[{"method":"status"},{"method":"nope"}]`, 403},
		{"GET", "/websocket", "", 403},
		{"GET", "/", "", 405},
		{"POST", "/status", "", 405},
		{"POST", "/", strings.Repeat("x", maxBody+1), 413},
		{"POST", "/", `[]`, 403},
		{"POST", "/", `{"method":`, 403},
	} {
		if w := statsCall(g, c.method, c.path, c.body); w.Code != c.status {
			t.Errorf("%s %s: got %d, want %d", c.method, c.path, w.Code, c.status)
		}
	}
	g.budget = 1
	if w := statsCall(g, "POST", "/", `{"method":"status"}`); w.Code != 503 {
		t.Errorf("busy returned %d", w.Code)
	}
	stats := readStats(t, g)
	want := map[string]uint64{"method_not_allowed": 3, "websocket": 1, "wrong_http_method": 2,
		"body_too_large": 1, "busy": 1, "invalid_rpc": 2, "search_unbounded": 0, "search_busy": 0}
	if !reflect.DeepEqual(stats.Refused, want) || stats.Held != 0 || stats.Methods["status"] != (methodReading{}) {
		t.Fatalf("refused = %v, held = %d, status = %+v", stats.Refused, stats.Held, stats.Methods["status"])
	}
}

// A client that leaves before the node answers is not a node failure and must not show as a 5xx in check gate.
func TestGateStatsClientGoneIsNotNodeFailure(t *testing.T) {
	g := newGate("http://node")
	g.client.Transport = proofTransport(func(r *http.Request) (*http.Response, error) {
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest("GET", "/status", nil).WithContext(ctx))
	got := readStats(t, g).Methods["status"]
	if got.Requests != 1 || got.Forwards != 1 || got.ClientGone != 1 || got.ServerErrors != 0 || got.NodeFailures != 0 {
		t.Fatalf("status after a client left: %+v, want one client_gone and no 5xx", got)
	}
}

func TestGateStatsForwardResults(t *testing.T) {
	g := newGate("http://node")
	g.client.Transport = proofTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.RawQuery {
		case "slow":
			time.Sleep(3 * time.Millisecond)
			return statsNode(201, "first"), nil
		case "redirect":
			return statsNode(302, "redirect"), nil
		case "client":
			return statsNode(418, "client"), nil
		case "server":
			return statsNode(502, "upstream"), nil
		default:
			return nil, errors.New("node unavailable")
		}
	})
	var bytes uint64
	for _, q := range []string{"slow", "redirect", "client", "server", "missing"} {
		bytes += uint64(statsCall(g, "GET", "/status?"+q, "").Body.Len())
	}
	got := readStats(t, g).Methods["status"]
	if got.Requests != 5 || got.Forwards != 5 || got.OK != 1 || got.ClientErrors != 1 ||
		got.ServerErrors != 2 || got.NodeFailures != 1 || got.Bytes != bytes ||
		got.MaxMS < 3 || got.TotalMS <= got.MaxMS {
		t.Fatalf("status: %+v, want %d bytes and one node failure", got, bytes)
	}
}

func TestGateStatsPublicRefused(t *testing.T) {
	g := newGate("http://node")
	g.client.Transport = proofTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("public stats request reached the node")
		return nil, nil
	})
	w := statsCall(g, "GET", "/gate-stats", "")
	want := `{"jsonrpc":"2.0","id":null,"error":{"code":-32601,"message":"method not allowed: gate-stats"}}`
	if w.Code != 403 || w.Body.String() != want {
		t.Fatalf("public stats returned %d: %s", w.Code, w.Body)
	}
}

func TestGateStatsJSON(t *testing.T) {
	before := time.Now().Truncate(time.Second)
	g := newGate("http://node")
	g.held.Store(17)
	stats := readStats(t, g)
	since, err := time.Parse(time.RFC3339, stats.Since)
	if err != nil || !strings.HasSuffix(stats.Since, "Z") || since.Before(before) || since.After(time.Now()) {
		t.Errorf("since = %q", stats.Since)
	}
	if stats.Held != 17 || len(stats.Methods) != len(allowed)+3 || len(stats.Refused) != 8 {
		t.Fatalf("stats shape: %+v", stats)
	}
	wantKeys := []string{"requests", "forwards", "2xx", "4xx", "5xx", "node_failures", "client_gone", "total_ms", "max_ms", "bytes"}
	w := statsCall(http.HandlerFunc(g.proofRPC), "GET", "/gate-stats", "")
	var raw struct {
		Methods map[string]map[string]json.RawMessage `json:"methods"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	for name := range allowed {
		if len(raw.Methods[name]) != len(wantKeys) {
			t.Errorf("%s fields: %v", name, raw.Methods[name])
		}
		for _, key := range wantKeys {
			if string(raw.Methods[name][key]) != "0" {
				t.Errorf("%s.%s = %s", name, key, raw.Methods[name][key])
			}
		}
	}
	if w := statsCall(http.HandlerFunc(g.proofRPC), "POST", "/gate-stats", ""); w.Code != 403 {
		t.Errorf("private POST stats returned %d", w.Code)
	}
}

func TestGateStatsConcurrent(t *testing.T) {
	g := newGate("http://node")
	g.client.Transport = proofTransport(func(*http.Request) (*http.Response, error) {
		return statsNode(200, "ok"), nil
	})
	const workers, calls = 16, 20
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range calls {
				statsCall(g, "GET", "/status", "")
				statsCall(g, "POST", "/", `[{"method":"status"},{"method":"tx"}]`)
				statsCall(g, "GET", "/nope", "")
				statsCall(http.HandlerFunc(g.proofRPC), "GET", "/gate-stats", "")
			}
		})
	}
	wg.Wait()
	stats := readStats(t, g)
	const n = workers * calls
	for method, requests := range map[string]uint64{"status": 2 * n, "tx": n, "batch": 0} {
		if got := stats.Methods[method].Requests; got != requests {
			t.Errorf("%s requests: got %d, want %d", method, got, requests)
		}
	}
	for _, method := range []string{"status", "batch"} {
		if got := stats.Methods[method]; got.Forwards != n || got.OK != n || got.Bytes != 2*n {
			t.Errorf("%s forwards: %+v", method, got)
		}
	}
	if stats.Refused["method_not_allowed"] != n || stats.Held != 0 {
		t.Errorf("refused = %v, held = %d", stats.Refused, stats.Held)
	}
}
