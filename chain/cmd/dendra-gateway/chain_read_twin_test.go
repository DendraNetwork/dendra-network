package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The reads a transaction and its settlement wait on are made twice over the same facts: by the
// old way (one `dendrad query` process per read, DENDRA_CHAIN_READ=cli) and by the new one (REST and
// CometBFT RPC from the gateway's own process). Each fact below is one state of the chain; both
// ways must read the same thing from it, and the REST way must start no process at all.

// twinFact is what the chain answers to one query: the text `dendrad` prints, and whether the
// node knows the thing at all (an unknown job, a transaction not yet included).
type twinFact struct {
	text    string
	unknown bool
}

type twinChain struct {
	t     *testing.T
	dir   string
	facts map[string]twinFact // commit, beacon, committee, tx, status
	cli   *chainClient
	rest  *chainClient
	asked int // requests the fake node received
}

const twinHash = "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789"

// newTwinChain starts a fake node on a loopback port and a fake `dendrad` that prints the same
// facts and logs every call it receives. The facts may change between reads.
func newTwinChain(t *testing.T) *twinChain {
	t.Helper()
	tc := &twinChain{t: t, dir: t.TempDir(), facts: map[string]twinFact{}}
	script := `#!/bin/sh
echo "$*" >> "$TWIN_DIR/calls"
case "$*" in
  *"query jobs get-commit"*) kind=commit ;;
  *"query jobs get-beacon"*) kind=beacon ;;
  *"query jobs assigned-committee"*) kind=committee ;;
  *"query tx "*) kind=tx ;;
  *status*) kind=status ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
if [ -f "$TWIN_DIR/$kind" ]; then cat "$TWIN_DIR/$kind"; else echo "Error: not found" >&2; exit 1; fi
`
	if err := os.WriteFile(filepath.Join(tc.dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", tc.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TWIN_DIR", tc.dir)

	// The same facts over HTTP, in the shape of the REST gateway and the CometBFT RPC.
	route := func(kind, id string, wrap func(string) string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			fact, ok := tc.facts[kind]
			if !ok || fact.unknown || !strings.HasSuffix(r.URL.Path, "/"+id) { // only the id the test asks about is known
				http.Error(w, `{"code":5,"message":"not found"}`, http.StatusNotFound)
				return
			}
			fmt.Fprint(w, wrap(fact.text))
		}
	}
	same := func(text string) string { return text }
	mux := http.NewServeMux()
	mux.HandleFunc("/dendra/jobs/v1/commit/", route("commit", "job__m1", same))
	mux.HandleFunc("/dendra/jobs/v1/beacon/", route("beacon", "job", same))
	mux.HandleFunc("/dendra/jobs/v1/assigned_committee/", route("committee", "job", same))
	mux.HandleFunc("/cosmos/tx/v1beta1/txs/"+twinHash, route("tx", twinHash, func(text string) string {
		return `{"tx":{"body":{},"auth_info":{}},"tx_response":` + text + `}`
	}))
	mux.HandleFunc("/status", route("status", "status", func(text string) string {
		return `{"jsonrpc":"2.0","id":-1,"result":` + text + `}`
	}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tc.asked++
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	tc.cli = newChainClient(&config{chainRead: "cli", env: envReader(nil)}, func(string, ...any) {})
	tc.rest = newChainClient(&config{chainRead: "rest", env: envReader(map[string]string{
		"DENDRA_REST_URL": server.URL, "DENDRA_RPC_URL": server.URL})}, func(string, ...any) {})
	return tc
}

// set states one fact: the file the fake dendrad prints, and the answer of the fake node.
func (tc *twinChain) set(kind string, fact twinFact) {
	tc.t.Helper()
	tc.facts[kind] = fact
	path := filepath.Join(tc.dir, kind)
	if fact.unknown {
		os.Remove(path)
		return
	}
	if err := os.WriteFile(path, []byte(fact.text+"\n"), 0600); err != nil {
		tc.t.Fatal(err)
	}
}

func (tc *twinChain) cliCalls() int {
	data, err := os.ReadFile(filepath.Join(tc.dir, "calls"))
	if err != nil {
		return 0
	}
	return strings.Count(string(data), "\n")
}

// both reads the same fact the old way, then the new way, and says how many processes each took.
func twinRead[T any](tc *twinChain, read func(*chainClient) T) (old, now T, oldCalls, newCalls int) {
	tc.t.Helper()
	before := tc.cliCalls()
	now = read(tc.rest)
	newCalls = tc.cliCalls() - before
	before = tc.cliCalls()
	old = read(tc.cli)
	oldCalls = tc.cliCalls() - before
	return old, now, oldCalls, newCalls
}

func TestChainReadTwinCommitAnchored(t *testing.T) {
	tc := newTwinChain(t)
	for _, fact := range []twinFact{
		{text: `{"commit":{"job_id":"job","result_commit":"abc"}}`},
		{text: `{"commit":{"resultCommit":"abc"}}`},
		{text: `{"commit":{"result_commit":""}}`},
		{text: `{"commit":null}`},
		{text: `{"commit":{"result_commit":false}}`},
		{text: `{"note":"result_commit"}`},
		{text: `{}`},
		{text: `commit: {result_commit: 1}`},
		{unknown: true},
	} {
		tc.set("commit", fact)
		old, now, oldCalls, newCalls := twinRead(tc, func(c *chainClient) bool { return c.commitAnchored("job__m1") })
		if old != now || oldCalls != 1 || newCalls != 0 {
			t.Errorf("commit %q (unknown %v): old %v (%d calls), new %v (%d calls)", fact.text, fact.unknown, old, oldCalls, now, newCalls)
		}
	}
	// A key that would read another route is refused before any request.
	for _, key := range []string{"", "..", "."} {
		before := tc.asked
		if tc.rest.commitAnchored(key) || tc.rest.getBeacon(key) != "" || tc.asked != before {
			t.Errorf("key %q was read or asked for", key)
		}
		if _, err := tc.rest.restCommittee(key); err == nil || tc.asked != before {
			t.Errorf("committee of %q was read or asked for", key)
		}
	}
}

func TestChainReadTwinBeacon(t *testing.T) {
	tc := newTwinChain(t)
	hexSeed := strings.Repeat("ab", 32)
	for _, fact := range []twinFact{
		{text: `{"beacon":{"seed":"` + hexSeed + `"}}`},
		{text: `{"beacon":{"seed":"1234:5"}}`},
		{text: `{"beacon":{"seed":"1234567890123456"}}`},
		{text: `{"beacon":{"seed":"short"}}`},
		{text: `{"beacon":{"seed":1234567890123456}}`},
		{text: `{"beacon":{}}`},
		{text: `{"beacon":5}`},
		{text: `{"note":"seed: 1234567890123456"}`},
		{unknown: true},
	} {
		tc.set("beacon", fact)
		old, now, oldCalls, newCalls := twinRead(tc, func(c *chainClient) string { return c.getBeacon("job") })
		if old != now || oldCalls != 1 || newCalls != 0 {
			t.Errorf("beacon %q (unknown %v): old %q (%d calls), new %q (%d calls)", fact.text, fact.unknown, old, oldCalls, now, newCalls)
		}
	}
}

func TestChainReadTwinCommittee(t *testing.T) {
	tc := newTwinChain(t)
	type committee struct {
		members []string
		failed  bool
	}
	for _, tcase := range []struct {
		fact twinFact
		k    int
		want committee
	}{
		{twinFact{text: `{"members":["a","b","c"]}`}, 0, committee{members: []string{"a", "b", "c"}}},
		{twinFact{text: `{"members":["a","b","c"]}`}, 2, committee{members: []string{"a", "b"}}},
		{twinFact{text: `{"members":["a","b"]}`}, 3, committee{failed: true}},
		{twinFact{text: `{"members":[]}`}, 1, committee{failed: true}},
		{twinFact{text: `{}`}, 1, committee{failed: true}},
		// A member that is no text names no miner: the committee is unreadable, never a list with a blank.
		{twinFact{text: `{"members":["a",null]}`}, 1, committee{failed: true}},
		{twinFact{text: `{"members":["a",7]}`}, 1, committee{failed: true}},
		{twinFact{text: `{"members":"a"}`}, 1, committee{failed: true}},
		{twinFact{unknown: true}, 1, committee{failed: true}},
	} {
		tc.set("committee", tcase.fact)
		old, now, oldCalls, newCalls := twinRead(tc, func(c *chainClient) committee {
			members, err := c.assignedCommittee("job", tcase.k, 1, 20*time.Millisecond)
			return committee{members, err != nil}
		})
		if !reflect.DeepEqual(old, now) || !reflect.DeepEqual(now, tcase.want) || newCalls != 0 || oldCalls < 1 {
			t.Errorf("committee %q k=%d (unknown %v): old %+v (%d calls), new %+v (%d calls), want %+v",
				tcase.fact.text, tcase.k, tcase.fact.unknown, old, oldCalls, now, newCalls, tcase.want)
		}
	}
}

func TestChainReadTwinTransaction(t *testing.T) {
	tc := newTwinChain(t)
	broadcast := `{"txhash":"` + twinHash + `","code":0}`
	response := func(height, code, fee string) string {
		return `{"txhash":"` + twinHash + `","height":"` + height + `","code":` + code +
			`,"raw_log":"the reason","tx":{"auth_info":{"fee":{"amount":` + fee + `}}}}`
	}
	for _, fact := range []twinFact{
		{text: response("12", "0", `[{"denom":"udndr","amount":"345"}]`)},
		{text: response("12", "5", `[{"denom":"udndr","amount":"345"}]`)},
		{text: response("12", "0", `[]`)},
		{text: response("12", "0", `[{"denom":"other","amount":"345"}]`)},
		{text: response("0", "0", `[]`)},
		{text: strings.Replace(response("12", "0", `[]`), twinHash, strings.Repeat("0", 64), 1)},
		{text: `not json`},
	} {
		tc.set("tx", fact)
		old, now, oldCalls, newCalls := twinRead(tc, func(c *chainClient) [2]string {
			rec, reason := c.txVerdict(broadcast, 1)
			code := "none"
			if rec.code != nil {
				code = fmt.Sprint(*rec.code)
			}
			return [2]string{fmt.Sprintf("%v %d %s %s", rec.class, rec.fee, rec.hash, code), reason}
		})
		if old != now || newCalls != 0 || oldCalls < 1 {
			t.Errorf("transaction %q: old %v (%d calls), new %v (%d calls)", fact.text, old, oldCalls, now, newCalls)
		}
	}
	// Not included yet: both ways keep waiting, then give an unknown outcome, never a verdict.
	tc.set("tx", twinFact{unknown: true})
	old, now, _, newCalls := twinRead(tc, func(c *chainClient) txClass {
		rec, _ := c.txVerdict(broadcast, 1)
		return rec.class
	})
	if old != txUnknown || now != txUnknown || newCalls != 0 {
		t.Errorf("a transaction not found: old %v, new %v, %d calls", old, now, newCalls)
	}
}

func TestChainReadTwinNetwork(t *testing.T) {
	tc := newTwinChain(t)
	for _, fact := range []twinFact{
		{text: `{"node_info":{"network":"dendra-test"}}`},
		{text: `{"NodeInfo":{"network":"dendra-test"}}`},
		{text: `{"node_info":{"network":"  "}}`},
		{text: `{"node_info":{"network":7}}`},
		{text: `{"node_info":null}`},
		{text: `{}`},
		{unknown: true},
	} {
		tc.set("status", fact)
		old, now, oldCalls, newCalls := twinRead(tc, func(c *chainClient) string { return c.servedNetwork() })
		if old != now || oldCalls != 1 || newCalls != 0 {
			t.Errorf("status %q (unknown %v): old %q (%d calls), new %q (%d calls)", fact.text, fact.unknown, old, oldCalls, now, newCalls)
		}
	}
	tc.set("status", twinFact{text: `{"node_info":{"network":"dendra-test"}}`})
	before := tc.cliCalls()
	if id, err := tc.rest.chainID(); id != "dendra-test" || err != nil || tc.cliCalls() != before {
		t.Errorf("chain id %q (%v) after %d processes", id, err, tc.cliCalls()-before)
	}
}
