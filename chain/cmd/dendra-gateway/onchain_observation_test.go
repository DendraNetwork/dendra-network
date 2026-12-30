package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A node can have made a block before the transaction index will serve it.
func TestBenchHistoryAfterBlock(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") != "payer" {
			t.Error("lost the query")
		}
		if count.Add(1) == 1 {
			http.Error(w, "index busy", 500)
			return
		}
		fmt.Fprint(w, `{"result":{"total_count":"9"}}`)
	}))
	defer server.Close()
	o := ownChain{rpc: server.URL, t: t}
	var got struct {
		Total string `json:"total_count"`
	}
	if !o.call("/tx_search", url.Values{"query": {"payer"}}, &got) || got.Total != "9" || count.Load() != 2 {
		t.Fatalf("after the refusal: count=%q requests=%d", got.Total, count.Load())
	}
}

// Only the bench's observations use this transport. It never wraps a gateway
// request, a replay or a submission. Follow chaincli.Fate's 24 turns, subject
// also to the original request deadline. Never retry a decoded answer.
type observationTransport struct {
	base  http.RoundTripper
	pause time.Duration
}

func (tr observationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	for attempt := 1; ; attempt++ {
		resp, err := tr.base.RoundTrip(req)
		retry := err != nil
		if err == nil {
			switch resp.StatusCode {
			case 408, 429, 500, 502, 503, 504:
				retry = true
			}
		}
		if !retry || attempt == 24 || req.Method != http.MethodGet || strings.Contains(req.URL.Path, "broadcast") {
			return resp, err
		}
		if resp != nil {
			resp.Body.Close()
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(tr.pause):
		}
	}
}

func observeNode(c *chainClient) *chainClient {
	return &chainClient{cfg: c.cfg, logf: c.logf,
		http: &http.Client{Transport: observationTransport{c.http.Transport, 2 * time.Second}}}
}

func (o *ownChain) balance(t *testing.T, addr string) int64 {
	t.Helper()
	amount, err := observeNode(o.read).balanceUdndr(addr)
	if err != nil {
		t.Fatalf("balance for %s: %v", addr, err)
	}
	return amount
}

type benchReply func(*http.Request) (*http.Response, error)

func (f benchReply) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestObservationStopsAtVerdict(t *testing.T) {
	for _, tc := range []struct {
		path        string
		code, calls int
	}{
		{"/tx_search", 500, 24}, {"/tx", 404, 1}, {"/tx", 400, 1}, {"/tx_search", 200, 1}, {"/broadcast_tx_sync", 500, 1},
	} {
		calls := 0
		transport := observationTransport{base: benchReply(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls > tc.calls {
				return nil, errors.New("retried a verdict")
			}
			return &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader("wrong amount"))}, nil
		})}
		req, _ := http.NewRequest("GET", "http://localhost"+tc.path, nil)
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.code || calls != tc.calls {
			t.Fatalf("%s: status %d after %d requests", tc.path, resp.StatusCode, calls)
		}
	}
}
