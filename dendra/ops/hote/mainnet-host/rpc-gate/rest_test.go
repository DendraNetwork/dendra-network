package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func restCall(g *gate, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	g.serveREST(w, r)
	return w
}

func TestRESTSearchBounded(t *testing.T) {
	n, g := newSearchNode(t)
	for who, query := range clientSearches {
		w := restCall(g, httptest.NewRequest("GET", txsPath+"?limit=20&order_by=ORDER_BY_DESC&page=1&query="+url.QueryEscape(query), nil))
		got := n.take()
		if w.Code != 200 || len(got) != 1 || !strings.HasPrefix(got[0], "GET "+txsPath+"?limit=20&order_by=ORDER_BY_DESC&page=1&query=") {
			t.Errorf("%s: %d %s, the node saw %v", who, w.Code, w.Body, got)
		}
	}
	for _, query := range unboundedSearches {
		w := restCall(g, httptest.NewRequest("GET", txsPath+"?limit=1&query="+url.QueryEscape(query), nil))
		want := 403
		if strings.Contains(query, broken) {
			want = 503
		}
		if got := n.take(); w.Code != want || len(got) != 0 {
			t.Errorf("%q: %d, want %d; the node saw %v", query, w.Code, want, got)
		}
	}
	for _, raw := range []string{"", "events=tx.height%3E0", "query=tx.height%3D5&query=tx.height%3E0", "a;query=tx.height%3D5"} {
		if w := restCall(g, httptest.NewRequest("GET", txsPath+"?"+raw, nil)); w.Code != 403 || len(n.take()) != 0 {
			t.Errorf("?%s: %d, want 403", raw, w.Code)
		}
	}
	w := restCall(g, httptest.NewRequest("GET", txsPath+"?query=tx.height%3E0", nil))
	if !strings.HasPrefix(w.Body.String(), `{"code":7,"message":"this search would read the whole history`) {
		t.Errorf("refusal %s", w.Body)
	}
	stats := readStats(t, g)
	if stats.Methods["rest_txs"].OK != uint64(len(clientSearches)) || stats.Refused["search_unbounded"] == 0 {
		t.Errorf("counts: %+v %v", stats.Methods["rest_txs"], stats.Refused)
	}
}

// Every other way to the search that the node answers, read on a disposable node of this chain.
func TestRESTSearchHasOneDoor(t *testing.T) {
	n, g := newSearchNode(t)
	const all = "?query=tx.height%3E0"
	for _, c := range [][3]string{
		{"GET", txsPath + ":" + all}, {"GET", txsPath + "/" + all}, {"GET", txsPath + "//" + all}, {"GET", "/cosmos/tx/v1beta1/%74xs" + all},
		{"GET", "/cosmos/tx/v1beta1/%2574xs" + all}, {"GET", "/cosmos//tx/v1beta1/txs" + all}, {"GET", "//cosmos/tx/v1beta1/txs" + all},
		{"GET", "/cosmos/tx/v1beta1/./txs" + all}, {"GET", "/x/../cosmos/tx/v1beta1/txs" + all}, {"GET", "/COSMOS/tx/v1beta1/txs" + all},
		{"GET", "/cosmos/tx/v1beta1/txs:GET" + all}, {"HEAD", txsPath + all}, {"PUT", txsPath + all}, {"GET", "/cosmos/tx/v1beta1/simulate" + all},
		{"POST", txsPath + "/AB" + all}, {"GET", txsPath + "/block/5:" + all},
		{"POST", "/cosmos.tx.v1beta1.Service/GetTxsEvent", "application/grpc-web+proto"},
		{"POST", "/x/cosmos.tx.v1beta1.Service/GetTxsEvent", "application/grpc-web-text"},
	} {
		target, _ := url.Parse("http://gate" + c[1])
		if strings.HasPrefix(c[1], "//") {
			target = &url.URL{Scheme: "http", Host: "gate", Path: "//cosmos/tx/v1beta1/txs", RawQuery: all[1:]}
		}
		r := httptest.NewRequest(c[0], "/", nil)
		r.URL = target
		r.Header.Set("Content-Type", c[2])
		if w := restCall(g, r); w.Code != 403 && w.Code != 405 || len(n.take()) != 0 {
			t.Errorf("%s %s: %d", c[0], c[1], w.Code)
		}
	}
	// A POST stays the broadcast it is: neither its type nor a header makes it the search.
	r := httptest.NewRequest("POST", txsPath+all, strings.NewReader("query=x"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("X-HTTP-Method-Override", "GET")
	var sent http.Header
	g.client.Transport = proofTransport(func(r *http.Request) (*http.Response, error) {
		sent = r.Header
		if r.Method != "POST" {
			t.Errorf("sent as %s", r.Method)
		}
		return statsNode(200, "{}"), nil
	})
	if w := restCall(g, r); w.Code != 200 || len(sent) != 1 || sent.Get("Content-Type") != "application/json" {
		t.Errorf("broadcast: %d, headers sent %v", w.Code, sent)
	}
}

func TestRESTPassesTheRest(t *testing.T) {
	n, g := newSearchNode(t)
	hash := strings.Repeat("AB", 32)
	for _, c := range [][3]string{
		{"GET", "/dendra/jobs/v1/params", ""},
		{"GET", "/dendra/jobs/v1/miner?pagination.limit=1000&pagination.key=a%2Bb%3D", ""},
		{"GET", "/cosmos/base/tendermint/v1beta1/blocks/latest", ""},
		{"GET", "/cosmos/bank/v1beta1/balances/" + wallet + "/by_denom?denom=udndr", ""},
		{"GET", "/cosmos/auth/v1beta1/module_accounts/", ""},
		{"GET", txsPath + "/" + hash, ""},
		{"GET", txsPath + "/block/349999?pagination.limit=100", ""},
		{"POST", txsPath, `{"tx_bytes":"AA==","mode":"BROADCAST_MODE_SYNC"}`},
		{"POST", "/cosmos/tx/v1beta1/simulate", `{"tx_bytes":"AA=="}`},
		{"OPTIONS", txsPath, ""},
		{"HEAD", "/dendra/jobs/v1/params", ""},
	} {
		r := httptest.NewRequest(c[0], c[1], strings.NewReader(c[2]))
		r.Header.Set("X-Cosmos-Block-Height", "42")
		w := restCall(g, r)
		want := c[0] + " " + c[1] + " " + c[2]
		if got := n.take(); w.Code != 200 || len(got) != 1 || got[0] != want || w.Header().Get("X-Cosmos-Block-Height") != "42" {
			t.Errorf("%s: %d, height %q, the node saw %q", want, w.Code, w.Header().Get("X-Cosmos-Block-Height"), got)
		}
	}
	if w := restCall(g, httptest.NewRequest("POST", txsPath, strings.NewReader(strings.Repeat("x", maxBody+1)))); w.Code != 413 {
		t.Errorf("a body too large: %d", w.Code)
	}
	g.budget = 1
	if w := restCall(g, httptest.NewRequest("POST", txsPath, strings.NewReader("{}"))); w.Code != 503 {
		t.Errorf("a body over the budget: %d", w.Code)
	}
	if held := g.held.Load(); held != 0 {
		t.Errorf("%d bytes still held", held)
	}
	n.srv.Close()
	if w := restCall(g, httptest.NewRequest("GET", "/dendra/jobs/v1/params", nil)); w.Code != 502 || !strings.Contains(w.Body.String(), `"code":14`) {
		t.Errorf("node gone: %d %s", w.Code, w.Body)
	}
}

// The RPC and the REST share the lanes: together they never pass the bound.
func TestRESTSharesTheLanes(t *testing.T) {
	n, g := newSearchNode(t)
	n.hold = make(chan struct{})
	g.laneWait = 30 * time.Millisecond
	query := "transfer.sender='" + wallet + "'"
	var others sync.WaitGroup
	for range cap(g.lanes[accountSearch]) {
		others.Go(func() { g.ServeHTTP(httptest.NewRecorder(), rpcForms(query)["path"]) })
		<-n.in
	}
	late, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	w := restCall(g, httptest.NewRequest("GET", txsPath+"?query="+url.QueryEscape(query), nil).WithContext(late))
	if w.Code != 503 {
		t.Errorf("an account search past the lanes the RPC took: %d, want 503", w.Code)
	}
	close(n.hold)
	others.Wait()
}

// The node's REST reads an argument named query[X] as the query X, and keeps one of the two at random (grpc-gateway v1.16.0,
// runtime/query.go::Parse): only the four arguments of the search go up, each once and by its exact name.
func TestRESTArgumentsClosed(t *testing.T) {
	n, g := newSearchNode(t)
	for _, extra := range []string{
		"query[message.sender%20EXISTS]=x", "query%5Bmessage.sender%20EXISTS%5D=x", "query[tx.height%3E0]", "query[]=tx.height%3E0",
		"%71uery[tx.height%3E0]=x", "Query=tx.height%3E0", "query.x=1", "limit[5]=1", "page[2]=1", "order_by[ORDER_BY_ASC]=x",
		"limit=1&limit=2", "page=1&page=2", "events=tx.height%3E0", "pagination.limit=5", "pagination[limit]=5", "=x", "other=",
	} {
		for _, raw := range []string{"query=tx.height%3D27&" + extra, extra + "&query=tx.height%3D27", extra} {
			w := restCall(g, httptest.NewRequest("GET", txsPath+"?"+raw, nil))
			if got := n.take(); w.Code != 403 || len(got) != 0 {
				t.Errorf("?%s: %d, the node saw %v", raw, w.Code, got)
			}
		}
	}
	w := restCall(g, httptest.NewRequest("GET", txsPath+"?query=tx.height%3D27&pagination.limit=5", nil))
	if !strings.Contains(w.Body.String(), "pagination.limit") || !strings.Contains(w.Body.String(), "query, page, limit and order_by") {
		t.Errorf("the refusal does not name the argument: %s", w.Body)
	}
	restCall(g, httptest.NewRequest("GET", txsPath+"?order_by=ORDER_BY_ASC&query=tx.height%3D27&limit=2&page=3", nil))
	if got := n.take(); len(got) != 1 || got[0] != "GET "+txsPath+"?limit=2&order_by=ORDER_BY_ASC&page=3&query=tx.height+%3D+27 " {
		t.Errorf("the node saw %q", got)
	}
}
