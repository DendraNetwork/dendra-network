package chaincli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const benchChain = "dendra-mainnet-1"

var benchNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// statusDoc is a /status answer of the RPC, in its JSON-RPC envelope: network, height, block time, catching_up
// (written as given, so that a case can omit it or give it another type).
func statusDoc(network, height string, at time.Time, catching string) []byte {
	sync := fmt.Sprintf(`"latest_block_height":%q,"latest_block_time":%q`, height, at.Format(time.RFC3339Nano))
	if catching != "" {
		sync += `,"catching_up":` + catching
	}
	return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":-1,"result":{"node_info":{"network":%q},"sync_info":{%s}}}`, network, sync))
}

func TestLocalReady(t *testing.T) {
	fresh := benchNow.Add(-6 * time.Second)
	cases := []struct {
		name string
		doc  []byte
		ok   bool
	}{
		{"synced", statusDoc(benchChain, "1200", fresh, "false"), true},
		{"synced, without the envelope", []byte(`{"node_info":{"network":"` + benchChain + `"},"sync_info":{"latest_block_height":"9","latest_block_time":"` +
			fresh.Format(time.RFC3339Nano) + `","catching_up":false}}`), true},
		{"catching up", statusDoc(benchChain, "1200", fresh, "true"), false},
		{"no catching_up flag", statusDoc(benchChain, "1200", fresh, ""), false},
		{"catching_up as a string", statusDoc(benchChain, "1200", fresh, `"false"`), false},
		{"another network", statusDoc("dendra-other", "1200", fresh, "false"), false},
		{"no network", statusDoc("", "1200", fresh, "false"), false},
		{"no block yet", statusDoc(benchChain, "0", fresh, "false"), false},
		{"a height that is not a number", statusDoc(benchChain, "-3", fresh, "false"), false},
		{"a stalled node", statusDoc(benchChain, "1200", benchNow.Add(-NodeMaxLag-time.Second), "false"), false},
		// Review A F6: a clock of this machine behind the chain's would hide a stalled node; a small skew is no reason.
		{"a block ten days ahead", statusDoc(benchChain, "1200", benchNow.Add(240*time.Hour), "false"), false},
		{"a block just past the bound ahead", statusDoc(benchChain, "1200", benchNow.Add(NodeMaxLag+time.Second), "false"), false},
		{"a block thirty seconds ahead", statusDoc(benchChain, "1200", benchNow.Add(30*time.Second), "false"), true},
		{"no block time", []byte(`{"result":{"node_info":{"network":"` + benchChain + `"},"sync_info":{"latest_block_height":"9","catching_up":false}}}`), false},
		{"not JSON", []byte("<html>"), false},
		{"no sync_info", []byte(`{"result":{"node_info":{"network":"` + benchChain + `"}}}`), false},
	}
	for _, c := range cases {
		why := LocalReady(c.doc, benchChain, benchNow, NodeMaxLag)
		if (why == "") != c.ok {
			t.Errorf("%s: %q, want usable %v", c.name, why, c.ok)
		}
	}
}

// fakeLocal is a node of this machine whose answer a test sets, and counts the readings.
type fakeLocal struct {
	doc   []byte
	err   error
	reads int
}

func (f *fakeLocal) status(string) ([]byte, error) { f.reads++; return f.doc, f.err }

func TestNodeChoiceFollowsTheLocalNode(t *testing.T) {
	now := benchNow
	local := &fakeLocal{doc: statusDoc(benchChain, "50", now, "true")}
	var lines []string
	n := &NodeChoice{Local: "tcp://127.0.0.1:26657", Remote: "https://api.example/rpc", ChainID: benchChain,
		Status: local.status, Now: func() time.Time { return now }, Log: func(l string) { lines = append(lines, l) }}

	if got := n.Node(); got != n.Remote || local.reads != 1 {
		t.Fatalf("syncing: %s after %d readings", got, local.reads)
	}
	// Within the period the answer is kept: no second reading.
	now = now.Add(NodeCheckEvery - time.Second)
	local.doc = statusDoc(benchChain, "60", now, "false")
	if got := n.Node(); got != n.Remote || local.reads != 1 {
		t.Fatalf("read again within the period: %s, %d readings", got, local.reads)
	}
	// Past the period the synced node is taken.
	now = now.Add(time.Second)
	if got := n.Node(); got != n.Local || local.reads != 2 {
		t.Fatalf("synced: %s after %d readings", got, local.reads)
	}
	// It stops answering: back to the network's node at the next reading.
	now = now.Add(NodeCheckEvery)
	local.err, local.doc = errors.New("connection refused"), nil
	if got := n.Node(); got != n.Remote {
		t.Fatalf("unreachable: %s", got)
	}
	// It answers again but its newest block is old: still the network's node, and no new line.
	now = now.Add(NodeCheckEvery)
	local.err, local.doc = nil, statusDoc(benchChain, "70", now.Add(-time.Hour), "false")
	if got := n.Node(); got != n.Remote {
		t.Fatalf("stalled: %s", got)
	}
	// A clock set back reads again at once.
	now = now.Add(-time.Hour)
	local.doc = statusDoc(benchChain, "71", now, "false")
	reads := local.reads
	if got := n.Node(); got != n.Local || local.reads != reads+1 {
		t.Fatalf("clock set back: %s, %d readings", got, local.reads-reads)
	}
	if len(lines) != 4 || !strings.Contains(lines[0], "network's node") || !strings.Contains(lines[0], "catching up") ||
		!strings.Contains(lines[1], "this machine's node") || !strings.Contains(lines[2], "connection refused") ||
		!strings.Contains(lines[3], "synced") {
		t.Fatalf("lines: %q", lines)
	}
}

// A call made while a reading runs is not held by it: it takes the last answer (the network's node before the first).
func TestNodeChoiceDoesNotWaitForAReading(t *testing.T) {
	release, entered := make(chan struct{}), make(chan struct{})
	n := &NodeChoice{Local: "tcp://127.0.0.1:26657", Remote: "https://api.example/rpc", ChainID: benchChain,
		Status: func(string) ([]byte, error) {
			close(entered)
			<-release
			return statusDoc(benchChain, "9", time.Now(), "false"), nil
		}}
	done := make(chan string)
	go func() { done <- n.Node() }()
	<-entered
	if got := n.Node(); got != n.Remote {
		t.Fatalf("a call during the first reading went to %s", got)
	}
	close(release)
	if got := <-done; got != n.Local {
		t.Fatalf("the reading answered %s", got)
	}
}

// Every call of Command that names the network's node goes to the chosen one; another node, none, or a value after
// "--" is left as it is.
func TestCommandRoutesTheNetworksNode(t *testing.T) {
	fake(t, `printf '%s ' "$@"`)
	remote, local := "https://api.example/rpc", "tcp://127.0.0.1:26657"
	synced := &fakeLocal{doc: statusDoc(benchChain, "9", time.Now(), "false")}
	t.Cleanup(func() { Choose(nil) })

	run := func(args ...string) string {
		out, _, err := Command("", args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(out)
	}
	if got := run("status", "--node", remote); got != "status --node "+remote {
		t.Fatalf("without a choice: %q", got)
	}
	Choose(&NodeChoice{Local: local, Remote: remote, ChainID: benchChain, Status: synced.status})
	for _, c := range []struct{ args, want string }{
		{"status --node " + remote, "status --node " + local},
		{"query tx H --node=" + remote, "query tx H --node=" + local},
		{"status --node https://other.example/rpc", "status --node https://other.example/rpc"},
		{"status", "status"},
		{"query jobs get-miner --node " + remote + " -- --node " + remote, "query jobs get-miner --node " + local + " -- --node " + remote},
	} {
		args := strings.Fields(c.args)
		if got := run(args...); got != c.want {
			t.Errorf("%q went as %q, want %q", c.args, got, c.want)
		}
		if strings.Join(args, " ") != c.args {
			t.Errorf("the caller's arguments were changed: %q", args)
		}
	}
	c := &Chain{Node: remote}
	if _, err := c.Read("status"); err == nil {
		t.Fatal("the fake answer is not JSON: Read should refuse it")
	}
	if synced.reads != 1 {
		t.Fatalf("%d readings of the local node within one period", synced.reads)
	}
	Choose(nil)
	if got := run("status", "--node", remote); got != "status --node "+remote {
		t.Fatalf("after the choice was removed: %q", got)
	}
}

func TestLocalStatusReadsTheRPC(t *testing.T) {
	doc := statusDoc(benchChain, "9", benchNow, "false")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(doc)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	for _, local := range []string{"tcp://" + host, "http://" + host} {
		if b, err := LocalStatus(local); err != nil || string(b) != string(doc) {
			t.Fatalf("%s: %q %v", local, b, err)
		}
	}
	for _, bad := range []string{"https://" + host, "tcp://192.0.2.1:26657", "unix:///tmp/x"} {
		if _, err := LocalStatus(bad); err == nil {
			t.Fatalf("read %s", bad)
		}
	}
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer gone.Close()
	if _, err := LocalStatus("tcp://" + strings.TrimPrefix(gone.URL, "http://")); err == nil {
		t.Fatal("a 503 was read as a status")
	}
}

func TestFailedLocalReadUsesRemoteImmediately(t *testing.T) {
	fake(t, `case "$*" in *127.0.0.1*) echo "connection refused" >&2; exit 1 ;; *) echo '{"challenge":"live"}';; esac`)
	n := &NodeChoice{Local: "tcp://127.0.0.1:26657", Remote: "https://rpc.example", ChainID: benchChain, Status: func(string) ([]byte, error) { return statusDoc(benchChain, "9", time.Now(), "false"), nil }}
	Choose(n)
	t.Cleanup(func() { Choose(nil) })
	if n.Node() != n.Local {
		t.Fatal("local RPC was not ready")
	}
	out, _, err := Command("", "query", "jobs", "get-avail-challenge", "--node", n.Remote)
	if err != nil || !strings.Contains(out, "live") || n.Node() != n.Remote {
		t.Fatalf("challenge after local outage: %q, %v, node %s", out, err, n.Node())
	}
}

func TestHTTPSLocalStatus(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = &http.Transport{DialTLSContext: func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr != "localhost:8443" {
			return nil, fmt.Errorf("unexpected address %s", addr)
		}
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			r, err := http.ReadRequest(bufio.NewReader(server))
			if err == nil && r.URL.Path == "/rpc/status" {
				fmt.Fprint(server, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
			}
		}()
		return client, nil
	}}
	doc, err := LocalStatus("https://localhost:8443/rpc")
	if err != nil || string(doc) != "{}" {
		t.Fatalf("HTTPS loopback status: %q, %v", doc, err)
	}
}

// A query to this machine's node gets the time of any CLI call: a page of 500 jobs on a CPU the judge's model keeps
// busy takes more than the status probe's 3 s, and moving to the network's node for it cost the judge its clock
// (audit of the judges, kit.md section 0.4). The status probe itself stays short.
func TestBusyLocalNodeKeepsItsQueries(t *testing.T) {
	fake(t, `case "$*" in
  status*127.0.0.1*) exec sleep 5 ;;
  *127.0.0.1*) sleep 4; echo '{"from":"local"}' ;;
  *) echo '{"from":"remote"}' ;;
esac`)
	n := &NodeChoice{Local: "tcp://127.0.0.1:26657", Remote: "https://rpc.example", ChainID: benchChain, Status: func(string) ([]byte, error) { return statusDoc(benchChain, "9", time.Now(), "false"), nil }}
	Choose(n)
	t.Cleanup(func() { Choose(nil) })
	out, _, err := Command("", "query", "jobs", "list-job", "--node", n.Remote)
	if err != nil || !strings.Contains(out, "local") || n.Node() != n.Local {
		t.Fatalf("a slow local query moved to the network's node: %q, %v, node %s", out, err, n.Node())
	}
	start := time.Now()
	out, _, err = Command("", "status", "--node", n.Remote)
	if err != nil || !strings.Contains(out, "remote") || time.Since(start) > 4500*time.Millisecond {
		t.Fatalf("a hung status probe was not cut short: %q, %v after %s", out, err, time.Since(start))
	}
}

// A node names a block in its status before the state of that block is written, and refuses a question about it until then. The
// first automatic stake of a miner failed on it (28 December), and the whole process moved to the network's node.
func TestAStateBehindTheTipIsAskedAgain(t *testing.T) {
	const future = "Error: rpc error: code = Unknown desc = cannot query with height in the future; please provide a valid height: invalid height"
	for _, c := range []struct {
		name, args, says string
		refusals, calls  int
		from             string
	}{
		{"the state arrives", "query auth account --height 9", future, 2, 3, "local"},
		{"another refusal", "query auth account --height 9", "Error: rpc error: code = Internal desc = broken", 2, 1, "remote"},
		{"a height that never comes", "query auth account --height 99", future, 1000, 0, "remote"},
	} {
		asked := filepath.Join(t.TempDir(), "asked")
		fake(t, `case "$*" in *127.0.0.1*) echo x >> '`+asked+`'; [ "$(wc -l < '`+asked+`')" -gt `+strconv.Itoa(c.refusals)+` ] || { echo '`+c.says+`' >&2; exit 1; }; echo '{"from":"local"}' ;; *) echo '{"from":"remote"}' ;; esac`)
		n := &NodeChoice{Local: "tcp://127.0.0.1:26657", Remote: "https://rpc.example", ChainID: benchChain, Status: func(string) ([]byte, error) { return statusDoc(benchChain, "9", time.Now(), "false"), nil }}
		Choose(n)
		t.Cleanup(func() { Choose(nil) })
		start := time.Now()
		out, _, err := Command("", append(strings.Fields(c.args), "--node", n.Remote)...)
		raw, _ := os.ReadFile(asked)
		calls := strings.Count(string(raw), "x")
		if err != nil || !strings.Contains(out, c.from) || c.calls != 0 && calls != c.calls || time.Since(start) > 10*time.Second {
			t.Errorf("%s: %q, %v after %d calls in %s", c.name, out, err, calls, time.Since(start))
		}
		if local := n.Node() == n.Local; local != (c.from == "local") {
			t.Errorf("%s: the miner now asks %s", c.name, n.Node())
		}
	}
	asked := filepath.Join(t.TempDir(), "asked")
	fake(t, `echo x >> '`+asked+`'; echo '`+future+`' >&2; exit 1`)
	Choose(nil)
	if _, _, err := Command("", "tx", "jobs", "add-stake"); err == nil {
		t.Error("a refused transaction was taken for sent")
	}
	if raw, _ := os.ReadFile(asked); strings.Count(string(raw), "x") != 1 {
		t.Errorf("a transaction was sent %d times", strings.Count(string(raw), "x"))
	}
}

func TestLocalNotFoundDoesNotSwitchRPC(t *testing.T) {
	fake(t, `case "$*" in *127.0.0.1*) echo 'Error: rpc error: code = NotFound desc = miner not found' >&2; exit 1 ;; *) echo '{}';; esac`)
	n := &NodeChoice{Local: "tcp://127.0.0.1:26657", Remote: "https://rpc.example", ChainID: benchChain, Status: func(string) ([]byte, error) { return statusDoc(benchChain, "9", time.Now(), "false"), nil }}
	Choose(n)
	t.Cleanup(func() { Choose(nil) })
	_, _, err := Command("", "query", "jobs", "get-miner", "--node", n.Remote)
	if err == nil || n.Node() != n.Local {
		t.Fatalf("valid local absence switched to %s", n.Node())
	}
}
