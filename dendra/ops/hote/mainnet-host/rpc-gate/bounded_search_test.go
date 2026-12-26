package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testHead = 350000
	wallet   = "dendra1sj0lwjfacw2gz66x3nl8vz5xwx8rtfekualc7q"
	unknown  = "dendra1yplpkg028n83vemp8wwr2acmstm5jpcdpnud0m"
	busy     = "dendra1zt2zcn7mc8nr6xh43gdwgpr0t4trfdxwpp6gss"
	vesting  = "dendra1usyuehd8vflepxeszx4vx84s4uxvjsmyd9ysxq"
	broken   = "dendra1grggya2q0j7sw7jgcm3fc47uzms92mfc2vh2az"
	feeTaker = "dendra17xpfvakm2amg962yls6f84z3kell8c5l27cvat"
	// signature is 64 bytes in base64, as the node indexes it.
	signature = "c2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlc2lnbmF0dXJlKw=="
	proof     = "message.action='/dendra.jobs.v1.MsgProveAvailability'"
)

// searchNode is a fake node, RPC and REST on one address. It records the searches and the broadcasts it receives.
type searchNode struct {
	mu   sync.Mutex
	seen []string
	size int           // bytes a search answers with; 0: a short answer
	hold chan struct{} // when set, a search answers once it can read from it
	in   chan struct{} // one value per search that arrived
	srv  *httptest.Server
}

func newSearchNode(t *testing.T) (*searchNode, *gate) {
	n := &searchNode{in: make(chan struct{}, 64)}
	n.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if address, ok := strings.CutPrefix(r.URL.Path, "/cosmos/auth/v1beta1/accounts/"); ok {
			if address == unknown {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, map[string]string{
				wallet:   `{"account":{"@type":"/cosmos.auth.v1beta1.BaseAccount","address":"x","sequence":"20000"}}`,
				busy:     `{"account":{"@type":"/cosmos.auth.v1beta1.BaseAccount","address":"x","sequence":"20001"}}`,
				vesting:  `{"account":{"@type":"/cosmos.vesting.v1beta1.DelayedVestingAccount","base_vesting_account":{"base_account":{"sequence":"3"}}}}`,
				feeTaker: `{"account":{"@type":"/cosmos.auth.v1beta1.ModuleAccount","base_account":{"sequence":"0"},"name":"fee_collector"}}`,
				broken:   `{"account":{"@type":"/some.new.Account"}}`,
			}[address])
			return
		}
		if r.URL.Path == "/status" {
			fmt.Fprintf(w, `{"result":{"sync_info":{"latest_block_height":"%d"}}}`, testHead)
			return
		}
		body := new(strings.Builder)
		_, _ = fmt.Fprint(body, readAll(r))
		n.mu.Lock()
		n.seen = append(n.seen, r.Method+" "+r.URL.RequestURI()+" "+body.String())
		size := n.size
		n.mu.Unlock()
		if n.hold != nil {
			n.in <- struct{}{}
			<-n.hold
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Cosmos-Block-Height", r.Header.Get("X-Cosmos-Block-Height"))
		if size > 0 {
			_, _ = w.Write(make([]byte, size))
			return
		}
		fmt.Fprint(w, `{"answer":"node"}`)
	}))
	t.Cleanup(n.srv.Close)
	g := newGate(n.srv.URL)
	g.rest = n.srv.URL
	return n, g
}

func readAll(r *http.Request) string {
	b := new(strings.Builder)
	buf := make([]byte, 4096)
	for {
		k, err := r.Body.Read(buf)
		b.Write(buf[:k])
		if err != nil {
			return b.String()
		}
	}
}

func (n *searchNode) take() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.seen
	n.seen = nil
	return out
}

// searches in every form of the RPC: by path quoted, by path in hexadecimal, JSON-RPC by name, by position, in a batch.
func rpcForms(query string) map[string]*http.Request {
	quoted, _ := json.Marshal(query)
	return map[string]*http.Request{
		"path":     httptest.NewRequest("GET", "/tx_search?per_page=1&query="+url.QueryEscape(string(quoted)), nil),
		"hex":      httptest.NewRequest("GET", fmt.Sprintf("/tx_search?per_page=1&query=0x%x", query), nil),
		"named":    httptest.NewRequest("POST", "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tx_search","params":{"query":`+string(quoted)+`,"per_page":"1"}}`)),
		"position": httptest.NewRequest("POST", "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tx_search","params":[`+string(quoted)+`,false,"1","1","asc"]}`)),
		"batch":    httptest.NewRequest("POST", "/", strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"status"},{"jsonrpc":"2.0","id":2,"method":"tx_search","params":{"query":`+string(quoted)+`}}]`)),
	}
}

// clientSearches are the searches the project's own clients send in public, with the file that sends each.
var clientSearches = map[string]string{
	"kit self-test, sites (checks_presence.go, miner-presence.mjs)": proof + " AND tx.height>=348480 AND tx.height<=350000",
	"kit self-test, registration (checks_presence.go)":              "message.action='/dendra.jobs.v1.MsgCreateMiner' AND tx.height>=348480 AND tx.height<=350000",
	"telemetry (totals.go), no upper side":                          proof + " AND tx.height>349280",
	"Discord bot (proof_window.go)":                                 "message.action='/cosmos.authz.v1beta1.MsgExec' AND tx.height>=348480 AND tx.height<=349200",
	"proof feed (proof_audits.py)":                                  "job_settled.job_id EXISTS AND tx.height >= 349000 AND tx.height <= 349127",
	"incident page (sites/main/incidents)":                          "message.action='/dendra.jobs.v1.MsgCreateMiner' AND tx.height<=349",
	"wallet, sent (wallet/web/index.html)":                          "transfer.sender='" + wallet + "'",
	"wallet, received (wallet/web/index.html)":                      "transfer.recipient='" + wallet + "'",
	"wallet of an address not yet on the chain":                     "transfer.recipient='" + unknown + "'",
	"payments of a payer (final_season_payout.py)":                  "message.sender='" + vesting + "'",
	"wallet, a transaction sent (cosmjs getTx)":                     "tx.hash='65DBBA7B453946B453DB01ED71ABE759CEF84110796F2DC818238095F54C71AE'",
	"device client, one sequence (sequence_proof.go)":               "tx.acc_seq='" + busy + "/25000'",
	"command line, one signature (dendrad query tx)":                "tx.signature='" + signature + "'",
	"accounts service, one block (commit_poll.go)":                  "message.action='/dendra.jobs.v1.MsgCreateCommit' AND tx.height = 349999",
	"accounts service, incoming transfers (funds.go)":               "coin_received.receiver='" + wallet + "' AND tx.height <= 350000",
}

var unboundedSearches = []string{
	"tx.height>=1", "tx.height > 0", "tx.height<=350000", "tx.height>=1 AND tx.height<=350000",
	"tx.height>=1 AND tx.height<=5001", "tx.height>=344000", proof, "message.action EXISTS", "message.module='jobs'",
	"transfer.sender CONTAINS 'dendra1'", "tx.fee CONTAINS 'u'",
	"transfer.recipient='" + feeTaker + "'", "message.sender='" + busy + "'", "message.sender='" + broken + "'",
	"transfer.sender='" + wallet + "' AND message.action EXISTS",
	"transfer.sender='" + wallet + "' AND tx.gas > 1",
	// Beside an account, the node reads each other condition over the whole history.
	strings.Repeat("message.module='jobs' AND ", 5) + "message.sender='" + unknown + "'",
	"transfer.sender='" + wallet + "' AND message.action='/cosmos.bank.v1beta1.MsgSend'",
	"transfer.sender='" + wallet + "' AND message.module='bank' AND tx.height <= 350000",
	"transfer.sender='" + wallet + "' AND transfer.recipient='" + wallet + "'",
	"tx.signature EXISTS", "tx.signature='AA=='", "tx.signature CONTAINS '" + signature + "'", "tx.signature='" + signature + "' AND message.action EXISTS",
	"message.memo='" + wallet + "'", "transfer.sender='dendra1'",
	// Heights the node reads otherwise than they look.
	"tx.height = 0 AND message.action EXISTS", "tx.height='0' AND message.action EXISTS",
	"tx.height='5' AND message.action EXISTS", "tx.height='5'", "message.action='/dendra.jobs.v1.MsgCreateJob' AND tx.height = '5'",
	"tx.height = 5 AND tx.height >= 1", "tx.height >= 349000 AND tx.height >= 1 AND tx.height <= 350000",
	"tx.height <= 5 AND tx.height <= 350000", "tx.height <= 5 AND tx.height <= 6", "tx.height = 5 AND tx.height = 6", "tx.height = 5.5",
	"tx.height = 0 AND tx.height = 5", "tx.height = 0 AND tx.height = 5 AND message.action EXISTS",
	"tx.height EXISTS", "tx.height CONTAINS '1'", "tx.height >= 349000 AND tx.height <= '350000'",
	"tx.height >= 9999999999999999999999 AND tx.height <= 9999999999999999999999",
	"block.height = 5", "tx.Height = 5", "tx.hash EXISTS", "tx.hash='00'",
	"tx.acc_seq='" + wallet + "/1' AND message.action EXISTS", "tx.acc_seq EXISTS", "tx.acc_seq='1'",
	// Text the gate cannot read.
	"", " ", "AND", "tx.height", "tx.height = 5 OR tx.height = 6", "tx.height = 5 AND", "tx.height = 5 AND AND",
	"tx.height = 5 message.action EXISTS", "a = '\"' AND tx.height = 5", "tx.height = 5\x00", "tx.h\u00e9ight = 5",
	"block.time >= TIME 2013-05-03T14:45:00Z AND tx.height = 5", "a.b = 'x' AND " + strings.Repeat("a", 520) + " = 5",
	strings.Repeat("a.b = 1 AND ", 6) + "tx.height = 5",
}

func TestClientSearchesPass(t *testing.T) {
	n, g := newSearchNode(t)
	for who, query := range clientSearches {
		for form, r := range rpcForms(query) {
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			if got := n.take(); w.Code != 200 || len(got) != 1 {
				t.Errorf("%s, by %s: %d %s, the node saw %v", who, form, w.Code, w.Body, got)
			}
		}
	}
}

func TestUnboundedSearchesRefused(t *testing.T) {
	n, g := newSearchNode(t)
	for _, query := range unboundedSearches {
		for form, r := range rpcForms(query) {
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			want := http.StatusForbidden
			if strings.Contains(query, broken) {
				want = http.StatusServiceUnavailable
			}
			if got := n.take(); w.Code != want || len(got) != 0 {
				t.Errorf("%q by %s: %d, want %d; the node saw %v", query, form, w.Code, want, got)
			}
		}
	}
	// Arguments that name no query, or two.
	for _, raw := range []string{"", "query=", "query=%22tx.height=5", "query=tx.height%3D5",
		"query=%22tx.height%3D5%22&query=%22tx.height%3E0%22", "query=;"} {
		if w := statsCall(g, "GET", "/tx_search?"+raw, ""); w.Code != 403 {
			t.Errorf("/tx_search?%s: %d, want 403", raw, w.Code)
		}
	}
	for _, params := range []string{`null`, `{}`, `[]`, `{"Query":"tx.height = 5"}`, `{"query":5}`, `{"query":null}`, `"tx.height = 5"`,
		`{"query":"tx.height = 5","query":"tx.height > 0"}`} {
		if w := statsCall(g, "POST", "/", `{"method":"tx_search","params":`+params+`}`); w.Code != 403 {
			t.Errorf("params %s: %d, want 403", params, w.Code)
		}
	}
	if got := n.take(); len(got) != 0 {
		t.Errorf("the node saw %v", got)
	}
	if stats := readStats(t, g); stats.Refused["search_unbounded"] == 0 || stats.Refused["search_busy"] == 0 {
		t.Errorf("refusals not counted: %v", stats.Refused)
	}
}

// The node receives the query the gate read, and the other arguments as they came.
func TestSearchSentAsRead(t *testing.T) {
	n, g := newSearchNode(t)
	statsCall(g, "GET", `/tx_search?query=%22%20tx.height%3E=349000%20%20AND%20tx.height%3C%20350000%20%22&per_page=100&page=2`, "")
	statsCall(g, "POST", "/", `{"jsonrpc":"2.0","id":3,"method":"tx_search","params":{"query":"tx.height=5","page":"2"}}`)
	want := []string{
		"GET /tx_search?page=2&per_page=100&query=" + url.QueryEscape(`"tx.height >= 349000 AND tx.height < 350000"`) + " ",
		`POST / {"jsonrpc":"2.0","id":3,"method":"tx_search","params":{"page":"2","query":"tx.height = 5"}}`,
	}
	if got := n.take(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the node saw\n%q, want\n%q", got, want)
	}
}

// A refusal tells the client what to send instead.
func TestSearchRefusalSaysWhat(t *testing.T) {
	_, g := newSearchNode(t)
	for query, want := range map[string]string{
		proof:                               "at most 5000 blocks",
		"message.sender='" + busy + "'":     busy + " signed 20001 transactions, over 20000",
		"message.sender='" + feeTaker + "'": feeTaker + " is a module of the chain",
		"tx.height>0":                       "the whole history (blocks 1 to 350000, the head of the chain): add tx.height >= A AND tx.height <= B",
		"tx.height>=1 AND tx.height<=9000":  "covers 9000 blocks (1 to 9000), over 5000: add",
		"tx.height>=300000":                 "covers 50001 blocks (300000 to 350000, the head of the chain), over 5000: add",
		"tx.height = '5'":                   "a whole number without quotes, not tx.height = '5'",
		"tx.height <= '5'":                  "a whole number without quotes, not tx.height <= '5'",
		"tx.height = 5.5":                   "a whole number without quotes, not tx.height = 5.5",
		"tx.height = 0":                     "tx.height = 0 covers no block, the first is 1",
		"tx.height >= 5 AND tx.height >= 6": "tx.height is bounded twice on one side",
		"tx.hash='00'":                      "64 hexadecimal digits in quotes, not tx.hash = '00'",
		"message.sender='" + wallet + "' AND message.module='jobs'": "search " + wallet + " alone",
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, rpcForms(query)["path"])
		var doc struct{ Error struct{ Message string } }
		if json.Unmarshal(w.Body.Bytes(), &doc) != nil || !strings.Contains(doc.Error.Message, want) {
			t.Errorf("%q: %s, want %q in it", query, w.Body, want)
		}
	}
}

// The application answers the same search under a name of its own, which abci_query reaches.
func TestSearchClosedInABCIQuery(t *testing.T) {
	n, g := newSearchNode(t)
	const path = "/cosmos.tx.v1beta1.Service/GetTxsEvent"
	for _, r := range []*http.Request{
		httptest.NewRequest("GET", "/abci_query?path=%22"+path+"%22&data=0x32", nil),
		httptest.NewRequest("GET", fmt.Sprintf("/abci_query?path=0x%x", path), nil),
		httptest.NewRequest("GET", "/abci_query?path=%22/cosmos.tx.v1beta1.Service/GetTxs\\u0045vent%22", nil),
		httptest.NewRequest("GET", "/abci_query?a;b&path=%22"+path+"%22", nil),
		httptest.NewRequest("POST", "/", strings.NewReader(`{"method":"abci_query","params":{"path":"`+path+`"}}`)),
		httptest.NewRequest("POST", "/", strings.NewReader(`{"method":"abci_query","params":["`+path+`","32","0",false]}`)),
		httptest.NewRequest("POST", "/", strings.NewReader(`[{"method":"status"},{"method":"abci_query","params":{"path":"`+path+`"}}]`)),
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if got := n.take(); w.Code != 403 || len(got) != 0 {
			t.Errorf("%s %s: %d, the node saw %v", r.Method, r.URL, w.Code, got)
		}
	}
	for _, r := range []*http.Request{
		httptest.NewRequest("GET", "/abci_query?path=%22/cosmos.tx.v1beta1.Service/Simulate%22&data=0x32", nil),
		httptest.NewRequest("GET", "/abci_query?path=%22/store/jobs/key%22&data=0x32", nil),
		httptest.NewRequest("POST", "/", strings.NewReader(`{"method":"abci_query","params":{"path":"/cosmos.tx.v1beta1.Service/Simulate","data":"32"}}`)),
		httptest.NewRequest("POST", "/", strings.NewReader(`{"method":"abci_query","params":["/store/jobs/key","32","0",false]}`)),
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if got := n.take(); w.Code != 200 || len(got) != 1 {
			t.Errorf("%s %s: %d, the node saw %v", r.Method, r.URL, w.Code, got)
		}
	}
}

// Past its lanes a search waits, then is refused; a client that leaves gives nothing back until the node has answered.
func TestSearchLanes(t *testing.T) {
	for kind, query := range map[searchKind]string{windowSearch: "tx.height>=349000 AND tx.height<=349010", accountSearch: "transfer.sender='" + wallet + "'"} {
		n, g := newSearchNode(t)
		n.hold = make(chan struct{})
		g.laneWait = 30 * time.Millisecond
		width := cap(g.lanes[kind])
		var wg sync.WaitGroup
		for range width {
			ctx, leave := context.WithCancel(context.Background())
			wg.Go(func() {
				defer func() { _ = recover() }()
				g.ServeHTTP(httptest.NewRecorder(), rpcForms(query)["path"].WithContext(ctx))
			})
			<-n.in
			leave()
		}
		w := httptest.NewRecorder()
		late, stop := context.WithTimeout(context.Background(), 5*time.Second)
		g.ServeHTTP(w, rpcForms(query)["named"].WithContext(late))
		stop()
		if w.Code != 503 || len(n.take()) != width {
			t.Errorf("kind %d: the search past %d lanes got %d", kind, width, w.Code)
		}
		// One block never waits: a wallet follows its transaction this way while others search.
		done := make(chan int)
		go func() {
			w := httptest.NewRecorder()
			g.ServeHTTP(w, rpcForms("tx.height = 5")["path"])
			done <- w.Code
		}()
		select {
		case <-n.in:
		case <-time.After(5 * time.Second):
			t.Fatalf("kind %d: a point search waited for a lane", kind)
		}
		close(n.hold)
		if code := <-done; code != 200 {
			t.Errorf("kind %d: point search %d", kind, code)
		}
		wg.Wait()
		w = httptest.NewRecorder()
		g.ServeHTTP(w, rpcForms(query)["path"])
		if w.Code != 200 {
			t.Errorf("kind %d: the lane was not given back: %d %s", kind, w.Code, w.Body)
		}
	}
}

// What the node does not say is never taken for a small cost.
func TestSearchNeedsTheNode(t *testing.T) {
	g := newGate("http://node")
	for _, status := range []int{200, 404, 500} {
		g.client.Transport = proofTransport(func(r *http.Request) (*http.Response, error) {
			if status == 500 {
				return nil, errors.New("node unavailable")
			}
			return statsNode(status, `{}`), nil
		})
		g.searches.Transport = g.client.Transport
		for _, query := range []string{"tx.height>349280", "tx.height>=1 AND tx.height<=99999", "transfer.sender='" + wallet + "'"} {
			w := httptest.NewRecorder()
			g.ServeHTTP(w, rpcForms(query)["path"])
			want := 503
			if status == 404 && strings.HasPrefix(query, "transfer") {
				want = 404 // an address the chain does not know: the search itself went to this node
			}
			if w.Code != want {
				t.Errorf("node answering %d, %q: %d, want %d", status, query, w.Code, want)
			}
		}
	}
}

// An answer under an error status is not one, however complete it looks.
func TestSearchIgnoresAnErrorsBody(t *testing.T) {
	g := newGate("http://node")
	g.client.Transport = proofTransport(func(r *http.Request) (*http.Response, error) {
		return statsNode(500, `{"result":{"sync_info":{"latest_block_height":"350000"}},"account":{"@type":"/cosmos.auth.v1beta1.BaseAccount","sequence":"1"}}`), nil
	})
	for _, query := range []string{"tx.height>349280", "transfer.sender='" + wallet + "'"} {
		if _, _, err := g.boundSearch(context.Background(), query); !errors.Is(err, errChainUnread) {
			t.Errorf("%q bounded from an error answer: %v", query, err)
		}
	}
}

// A range is read through the whole index even when it names one block: it takes a lane, only tx.height = N does not.
func TestSearchKinds(t *testing.T) {
	_, g := newSearchNode(t)
	for query, want := range map[string]searchKind{
		"message.action='x' AND tx.height = 5":                                   pointSearch,
		"message.action='x' AND tx.height >= 5 AND tx.height <= 5":               windowSearch,
		"tx.height = 5 AND message.action EXISTS":                                windowSearch,
		"tx.hash='" + strings.Repeat("AB", 32) + "'":                             pointSearch,
		"tx.acc_seq='" + wallet + "/7'":                                          pointSearch,
		"tx.signature='" + signature + "'":                                       pointSearch,
		"transfer.sender='" + wallet + "'":                                       accountSearch,
		"transfer.sender='" + wallet + "' AND tx.height >= 1 AND tx.height <= 9": windowSearch,
	} {
		if _, kind, err := g.boundSearch(context.Background(), query); err != nil || kind != want {
			t.Errorf("%q: kind %d, %v, want %d", query, kind, err, want)
		}
	}
}

// laneSearches are a window and an account search, by each door that takes a lane.
func laneSearches() map[string]func() *http.Request {
	out := map[string]func() *http.Request{}
	for kind, query := range map[string]string{"window": "tx.height>=349000 AND tx.height<=349010", "account": "transfer.sender='" + wallet + "'"} {
		for _, form := range []string{"path", "named", "batch"} {
			out[kind+" "+form] = func() *http.Request { return rpcForms(query)[form] }
		}
		out[kind+" rest"] = func() *http.Request {
			return httptest.NewRequest("GET", txsPath+"?query="+url.QueryEscape(query), nil)
		}
	}
	return out
}

// bothPorts serves the RPC and the REST of a gate on one address.
func bothPorts(g *gate) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/cosmos/") {
			g.serveREST(w, r)
			return
		}
		g.ServeHTTP(w, r)
	})
}

func laneWidth(g *gate, name string) int {
	if strings.HasPrefix(name, "window") {
		return cap(g.lanes[windowSearch])
	}
	return cap(g.lanes[accountSearch])
}

// Clients that ask and never read hold no lane: the node has done its work. Their connections are cut after answerTime.
func TestSlowReadersHoldNoLane(t *testing.T) {
	const size = 32 << 20
	for name, request := range laneSearches() {
		n, g := newSearchNode(t)
		n.size = size
		g.laneWait, g.answerTime = 300*time.Millisecond, time.Second
		var served atomic.Int32
		front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			served.Add(1)
			defer served.Add(-1)
			bothPorts(g).ServeHTTP(w, r)
		}))
		var slow []net.Conn
		for range laneWidth(g, name) {
			conn, err := net.Dial("tcp", strings.TrimPrefix(front.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.(*net.TCPConn).SetReadBuffer(2048)
			_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
			if err := request().Write(conn); err != nil {
				t.Fatal(err)
			}
			first := make([]byte, 12)
			if _, err := io.ReadFull(conn, first); err != nil || string(first) != "HTTP/1.1 200" {
				t.Fatalf("%s: a slow reader got %q, %v", name, first, err)
			}
			slow = append(slow, conn)
		}
		n.mu.Lock()
		n.size = 0
		n.mu.Unlock()
		w := httptest.NewRecorder()
		bothPorts(g).ServeHTTP(w, request())
		if w.Code != 200 {
			t.Errorf("%s: with every lane asked by a client that does not read, the next search got %d", name, w.Code)
		}
		if got := int(served.Load()); got != len(slow) {
			t.Errorf("%s: %d answers still being written, want %d", name, got, len(slow))
		}
		time.Sleep(g.answerTime + 500*time.Millisecond)
		if got := served.Load(); got != 0 {
			t.Errorf("%s: %d clients that do not read still hold an answer after %s", name, got, g.answerTime)
		}
		for _, conn := range slow {
			conn.Close()
		}
		front.Close()
	}
}

// The gate stops waiting before the node stops searching: the client is told, the lane stays taken.
func TestLaneHeldWhileTheNodeSearches(t *testing.T) {
	for name, request := range laneSearches() {
		n, g := newSearchNode(t)
		n.hold = make(chan struct{})
		g.laneWait, g.searchWait = 50*time.Millisecond, 50*time.Millisecond
		call := func() *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			bothPorts(g).ServeHTTP(w, request())
			return w
		}
		width := laneWidth(g, name)
		for range width {
			if w := call(); w.Code != 502 {
				t.Errorf("%s: a search the node has not finished got %d, want 502", name, w.Code)
			}
		}
		if w := call(); w.Code != 503 || len(n.take()) != width {
			t.Errorf("%s: with %d searches still running in the node, one more got %d", name, width, w.Code)
		}
		close(n.hold)
		g.laneWait, g.searchWait = 5*time.Second, 5*time.Second
		if w := call(); w.Code != 200 {
			t.Errorf("%s: the lane did not come back once the node answered: %d", name, w.Code)
		}
	}
}

// A search refused for want of a lane answers the request it was asked, says it is the server's state, and when to come back.
func TestBusyAnswersTheRequest(t *testing.T) {
	_, g := newSearchNode(t)
	g.laneWait = time.Millisecond
	for range cap(g.lanes[windowSearch]) {
		g.lanes[windowSearch] <- struct{}{}
	}
	const body = `{"jsonrpc":"2.0","id":77,"method":"tx_search","params":{"query":"tx.height>=349000 AND tx.height<=349010"}}`
	w := statsCall(g, "POST", "/", body)
	want := `{"jsonrpc":"2.0","id":77,"error":{"code":-32000,"message":"too many searches at once, try again"}}`
	if w.Code != 503 || w.Body.String() != want || w.Header().Get("Retry-After") == "" {
		t.Errorf("busy: %d %s, Retry-After %q", w.Code, w.Body, w.Header().Get("Retry-After"))
	}
	w = restCall(g, laneSearches()["window rest"]())
	if w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Errorf("busy by the REST: %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	// What to send instead is copied from the answer as it is.
	for _, r := range []*http.Request{rpcForms("tx.height>0")["path"], httptest.NewRequest("GET", txsPath+"?query=tx.height%3E0", nil)} {
		w := httptest.NewRecorder()
		bothPorts(g).ServeHTTP(w, r)
		if w.Code != 403 || !strings.Contains(w.Body.String(), "tx.height >= A AND tx.height <= B") {
			t.Errorf("refusal as sent: %d %s", w.Code, w.Body)
		}
	}
}
