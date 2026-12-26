package main

import (
	"fmt"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// The node's REST carries the same transaction search as its RPC (GET /cosmos/tx/v1beta1/txs). serveREST stands in
// front of it, on a port of its own (-rest-listen): it bounds that search like tx_search and passes the other public
// reads and the broadcast as they are. The services of the host read the node's REST on Docker's network, not here.

const txsPath = "/cosmos/tx/v1beta1/txs"

// txRoutes are the other calls of the transaction service, each spelled one way. The node also answers other spellings
// ("txs:" is the search again): under /cosmos/tx/, what is not listed is refused.
var txRoutes = []struct {
	method string
	form   *regexp.Regexp
}{
	{http.MethodGet, regexp.MustCompile(`^` + txsPath + `/[0-9A-Za-z]{1,128}$`)},
	{http.MethodGet, regexp.MustCompile(`^` + txsPath + `/block/[0-9]{1,19}$`)},
	{http.MethodPost, regexp.MustCompile(`^/cosmos/tx/v1beta1/(simulate|encode|decode|encode/amino|decode/amino)$`)},
}

func txRoute(method, path string) bool {
	for _, r := range txRoutes {
		if r.method == method && r.form.MatchString(path) {
			return true
		}
	}
	return false
}

func (g *gate) serveREST(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodOptions:
	default:
		g.stats.refuse(wrongHTTPMethod)
		refuseREST(w, http.StatusMethodNotAllowed, "method not allowed: "+r.Method)
		return
	}
	p, raw, kind, counters := r.URL.Path, r.URL.RawQuery, pointSearch, g.stats.methods["rest"]
	if clean := path.Clean(p); p != clean && p != clean+"/" || strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
		g.stats.refuse(methodNotAllowed)
		refuseREST(w, http.StatusForbidden, "only plain REST paths pass here")
		return
	}
	if strings.HasPrefix(strings.ToLower(p), "/cosmos/tx/") {
		switch {
		case p == txsPath && r.Method == http.MethodGet:
			counters = g.stats.methods["rest_txs"]
			args, err := searchArguments(raw)
			var clean string
			if err == nil {
				clean, kind, err = g.boundSearch(r.Context(), args.Get("query"))
			}
			if err != nil {
				g.refuseSearchREST(w, err)
				return
			}
			args.Set("query", clean)
			raw = args.Encode()
		case p == txsPath && r.Method == http.MethodPost, r.Method == http.MethodOptions, txRoute(r.Method, p):
		default:
			g.stats.refuse(methodNotAllowed)
			refuseREST(w, http.StatusForbidden, "not a call of the transaction service: "+r.Method+" "+p)
			return
		}
	}
	var body []byte
	if r.Method == http.MethodPost {
		b, held, err := g.readBody(http.MaxBytesReader(w, r.Body, maxBody))
		defer func() { g.held.Add(-held) }()
		if err == errBusy {
			g.stats.refuse(gateBusy)
			refuseREST(w, http.StatusServiceUnavailable, "too many bodies at once, try again")
			return
		}
		if err != nil {
			g.stats.refuse(bodyTooLarge)
			refuseREST(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("the body is over %d bytes or unreadable", maxBody))
			return
		}
		body = append([]byte{}, b...)
	}
	leave, err := g.enter(r.Context(), kind)
	if err != nil {
		g.refuseSearchREST(w, err)
		return
	}
	r = searching(r, kind, raw)
	g.stats.mu.Lock()
	counters.Requests++
	g.stats.mu.Unlock()
	// The node gets this path and these arguments, the height a client pins, and nothing else of the request: a header
	// can turn a POST into the search (X-HTTP-Method-Override).
	to := g.rest + (&url.URL{Path: p, RawQuery: raw}).String()
	header := http.Header{}
	if h := r.Header.Get("X-Cosmos-Block-Height"); h != "" {
		header.Set("X-Cosmos-Block-Height", h)
	}
	g.send(w, r.Context(), exchange{method: r.Method, url: to, body: body, header: header, counters: counters, leave: leave, refusal: refuseREST})
}

// searchArguments reads the arguments of a REST search: four names, each once. The node reads others as the query too:
// query[X] is the query X (grpc-gateway v1.16.0, runtime/query.go::Parse).
func searchArguments(raw string) (url.Values, error) {
	args, err := url.ParseQuery(raw)
	if err != nil || len(args["query"]) != 1 {
		return nil, errQuery
	}
	for name, values := range args {
		switch name {
		case "query", "page", "limit", "order_by":
			if len(values) == 1 {
				continue
			}
		}
		return nil, fmt.Errorf("this search takes query, page, limit and order_by, each once, not %q", name)
	}
	return args, nil
}

func (g *gate) refuseSearchREST(w http.ResponseWriter, err error) {
	status, reason := searchStatus(err)
	g.stats.refuse(reason)
	refuseREST(w, status, err.Error())
}

// refuseREST answers as the node's REST does, so a client reads the reason as it reads any error of the REST.
func refuseREST(w http.ResponseWriter, code int, why string) int {
	return writeRefusal(w, code, struct {
		Code    int      `json:"code"`
		Message string   `json:"message"`
		Details []string `json:"details"`
	}{map[int]int{http.StatusForbidden: 7, http.StatusServiceUnavailable: 14, http.StatusBadGateway: 14}[code], why, []string{}})
}
