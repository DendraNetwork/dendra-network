package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// The node's RPC accepts three forms, and the gate reads each one (CometBFT v0.39, rpc/jsonrpc/server):
//   - JSON-RPC: a POST to "/" holding one request object, or a batch (an array of them);
//   - by path: GET "/<method>?<arguments>";
//   - "/websocket": JSON-RPC over a websocket, where `subscribe` lives.
// Only the methods in `allowed` pass, in the first two forms; the websocket is closed (no public client subscribes:
// see `allowed`). Everything else is refused before the node sees a byte of it.

const (
	// maxBody is the node's own [rpc] max_body_bytes (dendra_host.sh::node_settings): a body the node would refuse
	// never crosses the gate either.
	maxBody = 1_000_000
	// maxBatch is the node's own [rpc] max_request_batch_size, CometBFT's default, which dendra_host.sh leaves as it
	// is: a larger batch the node would refuse anyway. A client that needs more sends several.
	maxBatch = 10
	// maxHeld bounds the bytes of every JSON-RPC body the gate holds at once, from the first byte read to the node's
	// answer: memory follows the bytes held, however many connections send them and however slowly. Decoding a body
	// costs a few times its size, so this stays well under the container's memory (compose/rpc-gate.yml). A body that
	// would go over is refused at once (503) and the client tries again; GET by path holds no body and never waits.
	maxHeld = 32 << 20
	// nodeREST is the node's REST, in the network namespace the gate shares with it.
	nodeREST = "http://127.0.0.1:1317"
)

// request is the JSON-RPC request the gate checks, and the only thing it forwards: the body goes up re-encoded from
// these four fields, so the node reads exactly the method the gate allowed. A duplicate key, a key spelled in another
// case, or a field the gate does not know cannot carry another method past it.
type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type gate struct {
	upstream string // "http://127.0.0.1:26657", no trailing slash
	client   *http.Client
	budget   int64        // maxHeld; a test lowers it
	held     atomic.Int64 // bytes of the bodies held now
	stats    *gateStats
	rest     string // the node's REST, "http://127.0.0.1:1317"; also read for what a search would cost
	lanes    map[searchKind]chan struct{}
	laneWait time.Duration
	// The searches that hold a lane have a client of their own: only these three bound them (bounded_search.go::ask).
	searches   *http.Client
	searchWait time.Duration // the client is told the node does not answer
	searchHold time.Duration // the lane comes back whatever the node does
	answerTime time.Duration // what a client has to read an answer, once the node gives it
}

// nodeClient talks to the node and nothing else: no proxy from the environment, no redirect followed. 0 sets no limit.
func nodeClient(header, whole time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			MaxConnsPerHost:       64,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: header,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       whole,
	}
}

func newGate(upstream string) *gate {
	return &gate{
		upstream: strings.TrimRight(upstream, "/"),
		client:   nodeClient(30*time.Second, 60*time.Second),
		budget:   maxHeld,
		stats:    newGateStats(),
		rest:     nodeREST,
		lanes:    map[searchKind]chan struct{}{windowSearch: make(chan struct{}, windowLanes), accountSearch: make(chan struct{}, accountLanes)},
		laneWait: 10 * time.Second,
		searches: nodeClient(0, 0), searchWait: 30 * time.Second, searchHold: 10 * time.Minute, answerTime: 15 * time.Second,
	}
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/":
		g.jsonRPC(w, r)
	case "/websocket":
		g.stats.refuse(websocketClosed)
		refuse(w, http.StatusForbidden, nil, "the websocket endpoint is closed")
	default:
		g.byPath(w, r)
	}
}

// byPath serves GET /<method>?<arguments> for an allowed method: the path and the query go up, no body, no header.
func (g *gate) byPath(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if !isAllowed(name) {
		g.stats.refuse(methodNotAllowed)
		refuse(w, http.StatusForbidden, nil, "method not allowed: "+name)
		return
	}
	raw, kind := r.URL.RawQuery, pointSearch
	if r.Method == http.MethodGet {
		var err error
		if raw, kind, err = g.boundPath(r.Context(), name, raw); err != nil {
			g.refuseSearch(w, nil, err)
			return
		}
	}
	leave, err := g.enter(r.Context(), kind)
	if err != nil {
		g.refuseSearch(w, nil, err)
		return
	}
	g.readPath(w, searching(r, kind, raw), name, g.stats.methods[name], leave)
}

// proofRPC is served on the Unix socket only. The public allowlist remains separate.
func (g *gate) proofRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/gate-stats" {
		g.serveStats(w)
		return
	}
	switch r.URL.Path {
	case "/status", "/header", "/block_search", "/block_results", "/tx_search":
		g.readPath(w, r, strings.TrimPrefix(r.URL.Path, "/"), nil, nil)
	default:
		refuse(w, http.StatusForbidden, nil, "method not allowed on the proof socket")
	}
}

// readPath sends a GET up. A search that holds a lane gives it back through leave; the others have none.
func (g *gate) readPath(w http.ResponseWriter, r *http.Request, name string, counters *methodStats, leave func()) {
	if r.Method != http.MethodGet {
		if counters != nil {
			g.stats.refuse(wrongHTTPMethod)
		}
		refuse(w, http.StatusMethodNotAllowed, nil, "only GET on a method path")
		return
	}
	if counters != nil {
		g.stats.mu.Lock()
		counters.Requests++
		g.stats.mu.Unlock()
	}
	u := g.upstream + "/" + name
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	g.send(w, r.Context(), exchange{method: http.MethodGet, url: u, counters: counters, leave: leave, refusal: refuseRPC})
}

// jsonRPC serves POST /: one request or a batch, all of it allowed or none of it sent.
func (g *gate) jsonRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// GET / would list every route of the node, the closed ones included.
		g.stats.refuse(wrongHTTPMethod)
		refuse(w, http.StatusMethodNotAllowed, nil, "JSON-RPC is a POST")
		return
	}
	body, held, err := g.readBody(http.MaxBytesReader(w, r.Body, maxBody))
	defer g.held.Add(-held)
	if errors.Is(err, errBusy) {
		g.stats.refuse(gateBusy)
		refuse(w, http.StatusServiceUnavailable, nil, "too many bodies at once, try again")
		return
	}
	if err != nil {
		g.stats.refuse(bodyTooLarge)
		refuse(w, http.StatusRequestEntityTooLarge, nil, fmt.Sprintf("the body is over %d bytes or unreadable", maxBody))
		return
	}
	selection := rpcSelection{refused: invalidRPC, bound: func(name string, params json.RawMessage) (json.RawMessage, searchKind, error) {
		return g.boundParams(r.Context(), name, params)
	}}
	out, id, err := filter(body, &selection)
	if err != nil {
		if selection.refused == searchUnbounded {
			g.refuseSearch(w, id, err)
			return
		}
		g.stats.refuse(selection.refused)
		refuse(w, http.StatusForbidden, id, err.Error())
		return
	}
	// The node runs a batch one request after the other: one lane holds it, that of its widest search.
	leave, err := g.enter(r.Context(), selection.kind)
	if err != nil {
		g.refuseSearch(w, id, err)
		return
	}
	r = searching(r, selection.kind, "")
	// Each request in a batch counts under its own method. The batch entry records the forward once,
	// including its time, status and bytes.
	g.stats.mu.Lock()
	for _, name := range selection.names[:selection.count] {
		if counters := g.stats.methods[name]; counters != nil {
			counters.Requests++
		}
	}
	g.stats.mu.Unlock()
	counters := g.stats.methods[selection.names[0]]
	if selection.batch {
		counters = g.stats.methods["batch"]
	}
	g.send(w, r.Context(), exchange{method: http.MethodPost, url: g.upstream + "/", body: out, counters: counters, leave: leave, refusal: refuseRPC})
}

var errBusy = errors.New("the gate holds its whole budget of bodies")

// readBody reads a body chunk by chunk, each chunk counted in the gate's budget before it is kept. It returns the
// bytes it counted, which the caller gives back once the node has answered.
func (g *gate) readBody(r io.Reader) (body []byte, held int64, err error) {
	buf := make([]byte, 32<<10)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			if g.held.Add(int64(n)) > g.budget {
				g.held.Add(-int64(n))
				return nil, held, errBusy
			}
			held += int64(n)
			body = append(body, buf[:n]...)
		}
		if rerr == io.EOF {
			return body, held, nil
		}
		if rerr != nil {
			return nil, held, rerr
		}
	}
}

type rpcSelection struct {
	names   [maxBatch]string
	count   int
	batch   bool
	refused refusalReason
	bound   func(method string, params json.RawMessage) (json.RawMessage, searchKind, error)
	kind    searchKind // the widest search among the requests
}

// limit bounds what one allowed request may search, and keeps the params to send.
func (s *rpcSelection) limit(req *request) error {
	params, kind, err := s.bound(req.Method, req.Params)
	if err != nil {
		s.refused = searchUnbounded
		return err
	}
	req.Params, s.kind = params, max(s.kind, kind)
	return nil
}

// filter reads a JSON-RPC body the way CometBFT does (an array first, then one object) and returns it re-encoded with the
// id of its one request, or the reason it is refused. One refused request refuses the whole batch: a batch is never sent
// in part.
func filter(body []byte, selection *rpcSelection) (out []byte, id json.RawMessage, err error) {
	var batch []json.RawMessage
	if json.Unmarshal(body, &batch) == nil {
		if len(batch) == 0 {
			return nil, nil, errors.New("an empty batch")
		}
		if len(batch) > maxBatch {
			return nil, nil, fmt.Errorf("a batch of %d requests, over %d", len(batch), maxBatch)
		}
		reqs := make([]request, len(batch))
		for i, raw := range batch {
			if err := check(raw, &reqs[i], &selection.refused); err != nil {
				return nil, nil, fmt.Errorf("batch refused whole, request %d: %w", i, err)
			}
			if err := selection.limit(&reqs[i]); err != nil {
				return nil, nil, fmt.Errorf("batch refused whole, request %d: %w", i, err)
			}
			selection.names[i] = reqs[i].Method
		}
		selection.count, selection.batch = len(reqs), true
		out, err = json.Marshal(reqs)
		return out, nil, err
	}
	var req request
	if err := check(body, &req, &selection.refused); err != nil {
		return nil, req.ID, err
	}
	if err := selection.limit(&req); err != nil {
		return nil, req.ID, err
	}
	selection.names[0], selection.count = req.Method, 1
	out, err = json.Marshal(req)
	return out, req.ID, err
}

func check(raw []byte, req *request, refused *refusalReason) error {
	if err := json.Unmarshal(raw, req); err != nil {
		return errors.New("not a JSON-RPC request")
	}
	if !isAllowed(req.Method) {
		*refused = methodNotAllowed
		return errors.New("method not allowed: " + req.Method)
	}
	return nil
}

func isAllowed(method string) bool {
	_, ok := allowed[method]
	return ok
}

// exchange is one request to the node; refusal writes the gate's own answer in the form of the port the client called.
type exchange struct {
	method, url string
	body        []byte
	header      http.Header
	counters    *methodStats
	leave       func() // gives back the lane a search holds; nil for the rest
	refusal     func(w http.ResponseWriter, code int, why string) int
}

func refuseRPC(w http.ResponseWriter, code int, why string) int { return refuse(w, code, nil, why) }

// send asks the node and writes its answer.
func (g *gate) send(w http.ResponseWriter, ctx context.Context, x exchange) {
	var status int
	var written int64
	var nodeFailure bool
	if x.counters != nil {
		start := time.Now()
		defer func() { g.stats.finish(x.counters, time.Since(start), status, written, nodeFailure) }()
	}
	var rd io.Reader
	if x.body != nil {
		rd = bytes.NewReader(x.body)
	}
	req, err := http.NewRequestWithContext(ctx, x.method, x.url, rd)
	if err != nil {
		if x.leave != nil {
			x.leave()
		}
		status = http.StatusBadRequest
		written = int64(x.refusal(w, status, "a request the gate cannot rebuild"))
		return
	}
	for name, values := range x.header {
		req.Header[name] = values
	}
	if x.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	var resp *http.Response
	if x.leave == nil {
		resp, err = g.client.Do(req)
	} else {
		var done context.CancelFunc
		resp, done, err = g.ask(req, x.leave)
		defer done()
		// The answer waits in the node until it is read. A test's writer has no deadline.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(g.answerTime))
	}
	if err != nil {
		// A client that left is not a node failure; the reply below is unchanged, only the count differs.
		if ctx.Err() == nil {
			status = http.StatusBadGateway
			nodeFailure = true
		}
		written = int64(x.refusal(w, http.StatusBadGateway, "the node does not answer"))
		return
	}
	defer resp.Body.Close()
	for _, name := range []string{"Content-Type", "X-Cosmos-Block-Height"} {
		if value := resp.Header.Get(name); value != "" {
			w.Header().Set(name, value)
		}
	}
	status = resp.StatusCode
	w.WriteHeader(status)
	if written, err = io.Copy(w, resp.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// refuse answers in JSON-RPC form, so a client reads the reason as it reads any RPC error.
func refuse(w http.ResponseWriter, code int, id json.RawMessage, why string) int {
	if len(id) == 0 || !json.Valid(id) {
		id = json.RawMessage("null")
	}
	type rpcError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	reason := rpcError{Code: -32601, Message: why} // method not found
	if code >= http.StatusInternalServerError {
		reason.Code = -32000 // the server's state, not the request
	}
	return writeRefusal(w, code, struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   rpcError        `json:"error"`
	}{"2.0", id, reason})
}

// writeRefusal keeps < and > as they are: a client copies what to send instead from the answer.
func writeRefusal(w http.ResponseWriter, code int, doc any) int {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(doc)
	w.Header().Set("Content-Type", "application/json")
	if code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}
	w.WriteHeader(code)
	written, _ := w.Write(bytes.TrimSpace(b.Bytes()))
	return written
}
