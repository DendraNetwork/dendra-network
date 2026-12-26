package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type proofTransport func(*http.Request) (*http.Response, error)

func (f proofTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProofRPCStaysPrivateAndReadOnly(t *testing.T) {
	g := newGate("http://node")
	var forwarded string
	g.client.Transport = proofTransport(func(r *http.Request) (*http.Response, error) {
		forwarded = r.URL.RequestURI()
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	for _, c := range []struct {
		handler http.Handler
		method  string
		path    string
		body    string
		want    int
	}{
		{g, "GET", "/block_search", "", 403},
		{g, "GET", "/block_results?height=1", "", 200},
		{g, "POST", "/", `{"jsonrpc":"2.0","id":1,"method":"block_search"}`, 403},
		{http.HandlerFunc(g.proofRPC), "GET", "/block_search?page=1", "", 200},
		{http.HandlerFunc(g.proofRPC), "GET", "/broadcast_tx_sync", "", 403},
		{http.HandlerFunc(g.proofRPC), "POST", "/block_results", "", 405},
	} {
		forwarded = ""
		w := httptest.NewRecorder()
		c.handler.ServeHTTP(w, httptest.NewRequest(c.method, c.path, strings.NewReader(c.body)))
		if w.Code != c.want || (c.want == 200 && forwarded != c.path) || (c.want != 200 && forwarded != "") {
			t.Errorf("%s %s: got status %d and upstream %q", c.method, c.path, w.Code, forwarded)
		}
	}
}
