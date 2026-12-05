package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every mainnet block carries the validators' vote extensions as an injected first entry that CometBFT
// indexes under tx.height but the node cannot decode: a bare height-range search answers HTTP 500
// ("tx parse error") on every range. The stage scan must ask only for entries that carry a message.
func TestStageScanSkipsInjectedVoteExtensions(t *testing.T) {
	w, _, _ := stepSetup(t, "10000", goodAnswer, 200)
	var phase, seen string
	w.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		if !strings.HasSuffix(r.URL.Path, "/txs") {
			t.Fatalf("unexpected stage query %s", r.URL)
		}
		seen = r.URL.Query().Get("query")
		if !strings.Contains(seen, "message.action EXISTS") {
			out.WriteHeader(500)
			out.WriteString(`{"code":13,"message":"expected 2 wire type, got 4: tx parse error","details":[]}`)
			return out.Result(), nil
		}
		out.WriteString(`{"total":"1","tx_responses":[{"height":"77","timestamp":"2026-12-01T12:07:00Z","code":0,"tx":{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgRevealVerdict","job_id":"w0123456789abcdef0123456789abcdef"}]}}}]}`)
		return out.Result(), nil
	})
	err := w.scanMessages(context.Background(), 70, 80, func(id, name string, r receipt) error { phase = id + "/" + name; return nil })
	if err != nil || phase != "w0123456789abcdef0123456789abcdef/verdict" {
		t.Fatalf("stage scan blocked by the injected entries: %q %v (query %q)", phase, err, seen)
	}
	if !strings.Contains(seen, "tx.height >= 70") || !strings.Contains(seen, "tx.height <= 80") {
		t.Fatalf("stage scan lost its height window: %q", seen)
	}
}
