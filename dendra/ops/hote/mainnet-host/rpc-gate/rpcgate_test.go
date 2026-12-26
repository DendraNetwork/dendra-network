package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Every route of CometBFT v0.39.4 (rpc/core/routes.go, the unsafe ones included) outside `allowed`, and spellings
// around a name: the gate must pass none of them.
var routes = []string{
	"subscribe", "unsubscribe", "unsubscribe_all", "health", "status", "net_info", "blockchain", "genesis",
	"genesis_chunked", "block", "block_by_hash", "block_results", "commit", "header", "header_by_hash", "check_tx", "tx",
	"tx_search", "block_search", "validators", "dump_consensus_state", "consensus_state", "consensus_params",
	"unconfirmed_txs", "num_unconfirmed_txs", "broadcast_tx_commit", "broadcast_tx_sync", "broadcast_tx_async",
	"abci_query", "abci_info", "broadcast_evidence", "dial_seeds", "dial_peers", "unsafe_flush_mempool",
}

var forbidden = func() []string {
	var out []string
	for _, r := range routes {
		if _, ok := allowed[r]; !ok {
			out = append(out, r)
		}
	}
	return append(out, "no_such_method", "", "NET_INFO", "net_info ", "/net_info", "Status")
}()

// The ones that name peers are never in the list, whatever is added to it later.
func TestPeerRoutesNeverAllowed(t *testing.T) {
	for _, m := range []string{"net_info", "dump_consensus_state", "consensus_state", "dial_seeds", "dial_peers", "unsafe_flush_mempool", "subscribe"} {
		if isAllowed(m) {
			t.Errorf("%s is allowed", m)
		}
	}
	for m := range allowed {
		found := false
		for _, r := range routes {
			found = found || r == m
		}
		if !found {
			t.Errorf("%s is allowed but is no CometBFT route", m)
		}
	}
}

// node is a fake CometBFT RPC that records what reaches it.
type node struct {
	mu   sync.Mutex
	seen []string // "<method> <path>?<query> <body>"
	srv  *httptest.Server
}

func newNode(t *testing.T) *node {
	n := &node{}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		n.mu.Lock()
		n.seen = append(n.seen, fmt.Sprintf("%s %s %s", r.Method, r.URL.RequestURI(), b))
		n.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"node":"answer"}}`)
	}))
	t.Cleanup(n.srv.Close)
	return n
}

func (n *node) calls() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.seen...)
}

func setup(t *testing.T) (*node, *httptest.Server) {
	n := newNode(t)
	g := httptest.NewServer(newGate(n.srv.URL))
	t.Cleanup(g.Close)
	return n, g
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func obj(method string) string {
	params := map[string]any{}
	if method == "tx_search" {
		params["query"] = "tx.height = 5" // a search says what it covers
	}
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 7, "method": method, "params": params})
	return string(b)
}

// Every forbidden method is refused under each of the three forms, and the node never sees it.
func TestForbiddenRefusedInEveryForm(t *testing.T) {
	n, g := setup(t)
	for _, m := range forbidden {
		if code, _ := post(t, g.URL+"/", obj(m)); code != http.StatusForbidden {
			t.Errorf("POST object %q: %d, want 403", m, code)
		}
		if code, _ := post(t, g.URL+"/", "["+obj(m)+"]"); code != http.StatusForbidden {
			t.Errorf("POST batch %q: %d, want 403", m, code)
		}
		if strings.ContainsAny(m, " /") || m == "" {
			continue // not a path a client can write as one segment; covered by TestPathTricks
		}
		if code, _ := get(t, g.URL+"/"+m); code != http.StatusForbidden {
			t.Errorf("GET /%s: %d, want 403", m, code)
		}
	}
	for _, m := range forbidden {
		if code := wsUpgrade(t, g.URL, m); code != http.StatusForbidden {
			t.Errorf("websocket %q: %d, want 403", m, code)
		}
	}
	if c := n.calls(); len(c) != 0 {
		t.Fatalf("the node saw %d calls: %v", len(c), c)
	}
}

// wsUpgrade opens a websocket handshake on /websocket, as CometBFT clients do, and returns the status; a 101 would
// be followed by the subscription, so anything but a refusal fails.
func wsUpgrade(t *testing.T, base, method string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+"/websocket", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	req.Header.Set("X-Then-Method", method)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// A batch that mixes allowed and forbidden methods is refused whole: the node sees none of it.
func TestMixedBatchRefusedWhole(t *testing.T) {
	n, g := setup(t)
	for _, m := range []string{"net_info", "dump_consensus_state", "consensus_state", "unsafe_flush_mempool"} {
		body := "[" + obj("status") + "," + obj(m) + "," + obj("abci_query") + "]"
		if code, resp := post(t, g.URL+"/", body); code != http.StatusForbidden || !strings.Contains(resp, "batch refused whole") {
			t.Errorf("mixed batch with %s: %d %s", m, code, resp)
		}
	}
	if c := n.calls(); len(c) != 0 {
		t.Fatalf("the node saw part of a refused batch: %v", c)
	}
}

// Every allowed method passes in the JSON-RPC forms and by path, and reaches the node unchanged.
func TestAllowedPass(t *testing.T) {
	n, g := setup(t)
	for m := range allowed {
		if code, resp := post(t, g.URL+"/", obj(m)); code != http.StatusOK || !strings.Contains(resp, "answer") {
			t.Errorf("POST %s: %d %s", m, code, resp)
		}
		args := "?height=5"
		if m == "tx_search" {
			args = "?query=%22tx.height=5%22"
		}
		if code, _ := get(t, g.URL+"/"+m+args); code != http.StatusOK {
			t.Errorf("GET /%s: %d", m, code)
		}
	}
	batch := "[" + obj("status") + "," + obj("abci_query") + "]"
	if code, _ := post(t, g.URL+"/", batch); code != http.StatusOK {
		t.Errorf("allowed batch: %d", code)
	}
	c := n.calls()
	if len(c) != 2*len(allowed)+1 {
		t.Fatalf("the node saw %d calls, want %d", len(c), 2*len(allowed)+1)
	}
	want := `POST / [{"jsonrpc":"2.0","id":7,"method":"status","params":{}},{"jsonrpc":"2.0","id":7,"method":"abci_query","params":{}}]`
	if c[len(c)-1] != want {
		t.Errorf("batch forwarded as\n%s\nwant\n%s", c[len(c)-1], want)
	}
	if !contains(c, "GET /status?height=5 ") {
		t.Errorf("GET by path not forwarded with its query: %v", c)
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// The body the node reads is rebuilt from the checked fields: a second method key, a key in capitals, or a field the
// gate does not know cannot carry a forbidden method past it.
func TestSmuggledMethodRefusedOrStripped(t *testing.T) {
	n, g := setup(t)
	refusedBodies := []string{
		`{"jsonrpc":"2.0","id":1,"method":"status","method":"net_info"}`,
		`{"jsonrpc":"2.0","id":1,"method":"status","Method":"net_info"}`,
		`{"jsonrpc":"2.0","id":1,"METHOD":"net_info"}`,
		`{"jsonrpc":"2.0","id":1,"method":"net_info"}`,
		`{"jsonrpc":"2.0","id":1,"method":["status"]}`,
		`{"jsonrpc":"2.0","id":1}`,
		`[[` + obj("status") + `]]`,
		`[]`, `null`, `"status"`, `{`, ``,
	}
	for _, b := range refusedBodies {
		if code, _ := post(t, g.URL+"/", b); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", b, code)
		}
	}
	if c := n.calls(); len(c) != 0 {
		t.Fatalf("the node saw %v", c)
	}
	code, _ := post(t, g.URL+"/", `{"jsonrpc":"2.0","id":1,"method":"status","Method":"status","path":"net_info","x":{"method":"net_info"}}`)
	c := n.calls()
	if code != http.StatusOK || len(c) != 1 || c[0] != `POST / {"jsonrpc":"2.0","id":1,"method":"status"}` {
		t.Fatalf("unknown fields not stripped: %d %v", code, c)
	}
}

// A batch over the bound is refused, and so is a body over the node's own limit.
func TestBounds(t *testing.T) {
	n, g := setup(t)
	parts := make([]string, maxBatch+1)
	for i := range parts {
		parts[i] = obj("status")
	}
	if code, _ := post(t, g.URL+"/", "["+strings.Join(parts[:maxBatch], ",")+"]"); code != http.StatusOK {
		t.Errorf("a batch of %d: %d, want 200", maxBatch, code)
	}
	if code, _ := post(t, g.URL+"/", "["+strings.Join(parts, ",")+"]"); code != http.StatusForbidden {
		t.Errorf("a batch of %d: %d, want 403", maxBatch+1, code)
	}
	big := `{"jsonrpc":"2.0","id":1,"method":"broadcast_tx_sync","params":{"tx":"` + strings.Repeat("A", maxBody) + `"}}`
	if code, _ := post(t, g.URL+"/", big); code != http.StatusRequestEntityTooLarge {
		t.Errorf("a body over %d bytes: %d, want 413", maxBody, code)
	}
	if c := n.calls(); len(c) != 1 {
		t.Fatalf("the node saw %d calls, want 1", len(c))
	}
	if maxBatch > 10 {
		t.Errorf("maxBatch %d is over the node's own max_request_batch_size, 10", maxBatch)
	}
}

// Bodies count against the gate's budget while they are held: one that would go over is refused before the node sees
// it, a smaller one passes, and every byte comes back once answered.
func TestBodyBudget(t *testing.T) {
	n := newNode(t)
	gt := newGate(n.srv.URL)
	gt.budget = 4000
	g := httptest.NewServer(gt)
	t.Cleanup(g.Close)
	big := `{"jsonrpc":"2.0","id":1,"method":"broadcast_tx_sync","params":{"tx":"` + strings.Repeat("A", 5000) + `"}}`
	if code, _ := post(t, g.URL+"/", big); code != http.StatusServiceUnavailable {
		t.Errorf("a body over the budget: %d, want 503", code)
	}
	if code, _ := post(t, g.URL+"/", obj("status")); code != http.StatusOK {
		t.Errorf("a body within the budget: %d, want 200", code)
	}
	if c := n.calls(); len(c) != 1 {
		t.Errorf("the node saw %d calls, want 1", len(c))
	}
	if h := gt.held.Load(); h != 0 {
		t.Errorf("%d bytes still held after every answer", h)
	}
}

// Paths: only "/<allowed method>" exactly, by GET; the route list on GET / and every spelling around a name are refused.
func TestPathTricks(t *testing.T) {
	n, g := setup(t)
	for _, p := range []string{"/", "//net_info", "/net_info/", "/v1/net_info", "/NET_INFO", "/net%5Finfo",
		"/status/../net_info", "/./net_info", "/status/", "//status", "/websocket?x=1", "/status%00", "/%2Fnet_info"} {
		code, _ := rawGet(t, g.URL, p)
		if code == http.StatusOK {
			t.Errorf("GET %s answered 200", p)
		}
	}
	if code, _ := post(t, g.URL+"/status", obj("status")); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /status: %d, want 405", code)
	}
	if c := n.calls(); len(c) != 0 {
		t.Fatalf("the node saw %v", c)
	}
}

// rawGet sends the request line exactly as written, without the client cleaning the path.
func rawGet(t *testing.T, base, path string) (int, string) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", path)
	b, _ := io.ReadAll(conn)
	var code int
	fmt.Sscanf(string(b), "HTTP/1.1 %d", &code)
	return code, string(b)
}

// The node down: the gate says so, it does not hang or pass anything else.
func TestNodeDown(t *testing.T) {
	n := newNode(t)
	url := n.srv.URL
	n.srv.Close()
	g := httptest.NewServer(newGate(url))
	defer g.Close()
	if code, _ := get(t, g.URL+"/status"); code != http.StatusBadGateway {
		t.Errorf("node down: %d, want 502", code)
	}
}

// The watchdog: quiet while the node answers, quits once it has not answered for the delay.
func TestWatchQuitsWhenTheNodeIsGone(t *testing.T) {
	n := newNode(t)
	g := newGate(n.srv.URL)
	quit := make(chan struct{})
	go watch(g, 3*time.Second, func() { close(quit) })
	select {
	case <-quit:
		t.Fatal("quit while the node answers")
	case <-time.After(4 * time.Second):
	}
	n.srv.Close()
	select {
	case <-quit:
	case <-time.After(8 * time.Second):
		t.Fatal("did not quit with the node gone")
	}
}

// The listener holds no more than its bound.
func TestLimitListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := limitListener(ln, 2)
	defer l.Close()
	accepted := make(chan net.Conn, 3)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(accepted); n != 2 {
		t.Fatalf("%d accepted, want 2", n)
	}
	(<-accepted).Close()
	time.Sleep(300 * time.Millisecond)
	if n := len(accepted); n != 2 {
		t.Fatalf("after one close, %d waiting, want 2", n)
	}
}

// A sealed jury's juror reads its jury clock through block_results (judge_sealed.go::juryClockAt): a judge that uses
// the public RPC never seals nor abstains when the gate refuses it.
func TestJudgeClockRouteAllowed(t *testing.T) {
	if !isAllowed("block_results") {
		t.Fatal("block_results is refused: a judge on the public RPC cannot read its jury clock")
	}
}
