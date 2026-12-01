package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The network command against a fake of the public endpoints on loopback. Nothing here reaches the
// network: the real addresses only appear as strings, in the test of the defaults.

// netNow is the clock of these tests; the latest block is 5 s old at that time.
var netNow = time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)

const (
	netHeight = 480000
	// 1000 blocks back is 5060 s before the latest block: 5.06 s per block.
	netFromHeight = 479000
	netSpan       = 5060 * time.Second
)

var netLatest = netNow.Add(-5 * time.Second)

const netInfoText = `# Dendra testnet - public network info.
CHAIN_ID=dendra-testnet
# Consensus epoch of the running network.
CONSENSUS_EPOCH=15
CONSENSUS_EPOCH_PROVEN=1
KIT_VERSION=4
DENDRA_FINAL_SEASON_URL=https://example.invalid/final-season/v1
KIT_MIN=3
KIT_DEADLINE=2026-10-24T12:00:00Z
REQUEST_PRICE_UDNDR=8280
`

const netCapacityJSON = `{"live_nodes":72,"known_nodes":86,"onchain":{"measured":true,"registered":127,"present":68},` +
	`"verified":{"live_nodes":68,"judge_roles":{"active":53,"mute":0,"off":14,"unknown":1},"kit_versions":{"4":57,"3":11}}}`

const netProposalsJSON = `{"proposals":[{"id":"3","title":"Set min_kit_version to 4","status":"PROPOSAL_STATUS_VOTING_PERIOD",` +
	`"voting_end_time":"2026-11-05T16:08:58.609757314Z","expedited":true}],"pagination":{"next_key":null,"total":"0"}}`

// A committee seed health with a decentralized seed at the current height: 5 contributors against a floor of 3,
// all of the power against a bar of 66.67 %. The 64-bit fields arrive as strings, as the gateway writes them.
const netSeedJSON = `{"committee_seed_source":"1","committee_min_vrf_contributors":"3","latest_seed_height":"480000",` +
	`"latest_contributors":"5","has_recent_seed":true,"current_height":"480000","contributor_power_bps":"10000",` +
	`"committee_min_vrf_power_bps":"6667"}`

const netSeasonJSON = `{"day":27,"ended":false,"rules":{"end_time":"2026-11-08T00:00:00Z"},"ungraded_ranked_days":[0,1,6]}`

type netFake struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	routes map[string]func(*http.Request) (int, string)
	calls  []string // method and path with query of every request
}

// newNetFake serves the healthy network. A test replaces a route to break or change one endpoint.
func newNetFake(t *testing.T) *netFake {
	t.Helper()
	f := &netFake{t: t, routes: map[string]func(*http.Request) (int, string){}}
	body := func(s string) func(*http.Request) (int, string) {
		return func(*http.Request) (int, string) { return 200, s }
	}
	f.routes["/rpc/status"] = body(rpcJSON(strconv.Itoa(netHeight), netLatest.Format(time.RFC3339Nano), false))
	f.routes["/rpc/block"] = func(r *http.Request) (int, string) {
		h, err := strconv.Atoi(r.URL.Query().Get("height"))
		if err != nil {
			return 400, "bad height"
		}
		return 200, blockJSON(h, netLatest.Add(-netSpan).Format(time.RFC3339Nano))
	}
	f.routes["/capacity"] = body(netCapacityJSON)
	f.routes["/network-info.txt"] = body(netInfoText)
	f.routes["/rest/cosmos/gov/v1/proposals"] = func(r *http.Request) (int, string) {
		// The request must ask for the proposals in their voting period, and say how many it takes.
		if r.URL.Query().Get("proposal_status") != govVoting || r.URL.Query().Get("pagination.limit") == "" {
			return 400, `{"message":"the request does not filter on the voting period"}`
		}
		return 200, netProposalsJSON
	}
	f.routes["/final-season/v1/status"] = body(netSeasonJSON)
	f.routes["/rest/dendra/jobs/v1/params"] = body(`{"params":{"min_stake":"1000000","min_kit_version":"4","audit_sample_bps":"2000"}}`)
	f.routes["/rest/dendra/jobs/v1/committee_seed_health"] = body(netSeedJSON)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.RequestURI())
		route := f.routes[r.URL.Path]
		f.mu.Unlock()
		if route == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		code, b := route(r)
		w.WriteHeader(code)
		fmt.Fprint(w, b)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func blockJSON(height int, ts string) string {
	return fmt.Sprintf(`{"result":{"block":{"header":{"height":%q,"time":%q}}}}`, strconv.Itoa(height), ts)
}

func (f *netFake) body(path, s string) {
	f.routes[path] = func(*http.Request) (int, string) { return 200, s }
}

func (f *netFake) fail(path string, code int) {
	f.routes[path] = func(*http.Request) (int, string) { return code, "unavailable" }
}

func (f *netFake) env(extra map[string]string) func(string) string {
	m := map[string]string{
		setNetRPC: f.srv.URL + "/rpc", setNetREST: f.srv.URL + "/rest", setNetCapacity: f.srv.URL + "/capacity",
		setNetInfo: f.srv.URL + "/network-info.txt", setProgramme: f.srv.URL + "/final-season/v1",
	}
	for k, v := range extra {
		m[k] = v
	}
	return func(k string) string { return m[k] }
}

// run loads the settings, runs the command on the fake clock and returns its output and exit code.
func (f *netFake) run(extra map[string]string) (string, int) {
	f.t.Helper()
	nc, err := loadNetConfig(f.env(extra))
	if err != nil {
		f.t.Fatal(err)
	}
	var out bytes.Buffer
	a := newApp(nc.appConfig(), &out)
	a.now = func() time.Time { return netNow }
	code := a.cmdNetwork(nc)
	return out.String(), code
}

const healthyOutput = `network     read at 2026-11-05 10:00:00 UTC
height      480,000, block of 2026-11-05 09:59:55 UTC (5 s ago)
interval    5.06 s per block over the last 1,000 blocks (479,000 to 480,000)
epoch       15
kit         version 4, floor 3 from 2026-10-24 12:00 UTC
min kit     4 (on-chain params.min_kit_version of x/jobs)
seed        decentralized, latest seed at height 480,000, 5 contributors (floor 3), 100.00 % of the power (bar 66.67 %)
vrf key     not configured (set DENDRA_ALERT_NET_VRF_OPERATOR and DENDRA_ALERT_NET_VRF_PUBKEY)
on chain    127 registered, 68 present
nodes       72 live, 68 proven
kits        kit 4: 57, kit 3: 11 (proven nodes)
judges      53 active, declared
proposals   1 in their voting period
            #3 "Set min_kit_version to 4", ends 2026-11-05 16:08 UTC (in 6 h), expedited
season      day 27, ends 2026-11-08 00:00 UTC (in 2 days)
ungraded    ranked days 0,1,6
`

func TestNetworkNormalReply(t *testing.T) {
	f := newNetFake(t)
	out, code := f.run(nil)
	if code != 0 {
		t.Errorf("a network read in full must exit 0, got %d", code)
	}
	if out != healthyOutput {
		t.Errorf("output differs.\ngot:\n%s\nwant:\n%s", out, healthyOutput)
	}
	// The interval is measured on the block 1000 blocks back, and every request is a read.
	want := "GET /rpc/block?height=" + strconv.Itoa(netFromHeight)
	found := false
	for _, c := range f.calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Errorf("a request that is not a GET: %s", c)
		}
		if c == want {
			found = true
		}
	}
	if !found {
		t.Errorf("no request %q among %v", want, f.calls)
	}
}

func TestNetworkWindowSettingAndYoungChain(t *testing.T) {
	f := newNetFake(t)
	f.routes["/rpc/block"] = func(r *http.Request) (int, string) {
		h, _ := strconv.Atoi(r.URL.Query().Get("height"))
		return 200, blockJSON(h, netLatest.Add(-100*time.Second).Format(time.RFC3339Nano))
	}
	out, code := f.run(map[string]string{setNetWindow: "50"})
	if code != 0 {
		t.Errorf("exit %d", code)
	}
	contains(t, "window 50", out, "2.00 s per block over the last 50 blocks (479,950 to 480,000)")
	// A chain younger than the window measures from block 1.
	f.body("/rpc/status", rpcJSON("11", netLatest.Format(time.RFC3339Nano), false))
	out, code = f.run(nil)
	if code != 0 {
		t.Errorf("exit %d", code)
	}
	contains(t, "young chain", out, "10.00 s per block over the last 10 blocks (1 to 11)")
}

// The feeds leave a zero out: the registry sends no count of 0, the programme no day 0 and no false, the
// file no kit lines while none is announced. Each reads as that zero, and the command exits 0.
func TestNetworkReplyWithZeroFieldsOmitted(t *testing.T) {
	f := newNetFake(t)
	f.body("/capacity", `{"onchain":{"measured":true},"verified":{"judge_roles":{}}}`)
	f.body("/final-season/v1/status", `{"rules":{"end_time":"2026-11-08T00:00:00Z"},"ungraded_ranked_days":[]}`)
	f.body("/rest/cosmos/gov/v1/proposals", `{}`)
	f.body("/rest/dendra/jobs/v1/params", `{"params":{"min_stake":"1000000"}}`)
	f.body("/network-info.txt", "CONSENSUS_EPOCH=15\nCHAIN_ID=dendra-testnet\n")
	out, code := f.run(nil)
	if code != 0 {
		t.Errorf("zero fields omitted must exit 0, got %d:\n%s", code, out)
	}
	if strings.Contains(out, "?") {
		t.Errorf("a figure the feeds leave out is a zero, not unknown:\n%s", out)
	}
	for _, want := range []string{
		"kit         version none announced, floor none announced\n",
		"min kit     0 (no floor enforced on chain; params.min_kit_version of x/jobs)\n",
		"on chain    0 registered, 0 present\n",
		"nodes       0 live, 0 proven\n",
		"kits        none (proven nodes)\n",
		"judges      0 active, declared\n",
		"proposals   none in their voting period\n",
		"season      day 0, ends 2026-11-08 00:00 UTC (in 2 days)\n",
		"ungraded    no ranked day without a grade\n",
	} {
		contains(t, "zero fields", out, want)
	}
}

// A figure that is null is one the feed could not measure: unknown, not zero.
func TestNetworkNullAndMalformedFiguresAreUnknown(t *testing.T) {
	cases := []struct {
		name, path, body string
		line, reason     string
	}{
		{"registry did not measure the chain", "/capacity",
			`{"live_nodes":3,"onchain":{"measured":false},"verified":{"live_nodes":3,"judge_roles":{"active":1},"kit_versions":{"4":3}}}`,
			"on chain    ?\n", "did not measure the on-chain figures"},
		{"null judge section", "/capacity",
			`{"live_nodes":3,"onchain":{"measured":true},"verified":{"live_nodes":3,"judge_roles":null,"kit_versions":{"4":3}}}`,
			"judges      ? active, declared\n", "verified.judge_roles.active"},
		{"kit key not a number", "/capacity",
			`{"live_nodes":3,"onchain":{"measured":true},"verified":{"live_nodes":3,"judge_roles":{},"kit_versions":{"x":3}}}`,
			"kits        ?\n", "not a kit number"},
		{"null ended", "/final-season/v1/status",
			`{"day":3,"ended":null,"rules":{"end_time":"2026-11-08T00:00:00Z"},"ungraded_ranked_days":[]}`,
			"season      ?\n", "could not measure ended"},
		{"list of ungraded days absent", "/final-season/v1/status",
			`{"day":3,"ended":false,"rules":{"end_time":"2026-11-08T00:00:00Z"}}`,
			"ungraded    ?\n", "lacks ungraded_ranked_days"},
		{"proposal of another status", "/rest/cosmos/gov/v1/proposals",
			`{"proposals":[{"id":"9","title":"t","status":"PROPOSAL_STATUS_PASSED","voting_end_time":"2026-11-05T16:00:00Z"}]}`,
			"proposals   ?\n", "PROPOSAL_STATUS_PASSED"},
		{"proposal without end time", "/rest/cosmos/gov/v1/proposals",
			`{"proposals":[{"id":"9","title":"t","status":"PROPOSAL_STATUS_VOTING_PERIOD"}]}`,
			`#9 "t", ends ?`, "no readable voting_end_time"},
		{"more than one page", "/rest/cosmos/gov/v1/proposals",
			`{"proposals":[],"pagination":{"next_key":"AAEC"}}`,
			"proposals   ?\n", "not read in full"},
		{"on-chain floor not a number", "/rest/dendra/jobs/v1/params", `{"params":{"min_kit_version":"four"}}`,
			"min kit     ?\n", "min_kit_version is not a whole number"},
		{"on-chain floor null", "/rest/dendra/jobs/v1/params", `{"params":{"min_kit_version":null}}`,
			"min kit     ?\n", "min_kit_version is not a whole number"},
		{"epoch not digits", "/network-info.txt", "CONSENSUS_EPOCH=fifteen\n",
			"epoch       ?\n", "CONSENSUS_EPOCH"},
		{"no epoch", "/network-info.txt", "KIT_MIN=3\nKIT_DEADLINE=2026-10-24T12:00:00Z\n",
			"epoch       ?\n", "CONSENSUS_EPOCH"},
		{"kit floor not a number", "/network-info.txt", "CONSENSUS_EPOCH=15\nKIT_MIN=03\n",
			"floor ?", "KIT_MIN is not a kit number"},
		{"deadline not an instant", "/network-info.txt", "CONSENSUS_EPOCH=15\nKIT_MIN=3\nKIT_DEADLINE=tomorrow\n",
			"", "KIT_DEADLINE does not read"},
		{"block 1000 back is another block", "/rpc/block", blockJSON(7, netLatest.Format(time.RFC3339Nano)),
			"interval    ? (asked over the last 1,000 blocks)\n", "answered the block"},
		{"block times that do not increase", "/rpc/block", blockJSON(netFromHeight, netLatest.Add(time.Second).Format(time.RFC3339Nano)),
			"interval    ?", "no interval can be measured"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newNetFake(t)
			if c.path == "/rpc/block" {
				f.body("/rpc/block", c.body)
			} else {
				f.body(c.path, c.body)
			}
			out, code := f.run(nil)
			if code != 1 {
				t.Errorf("exit %d, want 1:\n%s", code, out)
			}
			if c.line != "" {
				contains(t, c.name, out, c.line)
			}
			contains(t, c.name, out, "unreadable  ")
			contains(t, c.name, out, c.reason)
		})
	}
}

// A source that fails shows "?" for its figures and exits 1; the other sources are still read and shown.
func TestNetworkFailedEndpoint(t *testing.T) {
	cases := []struct {
		path   string
		source string
		shows  []string // lines of the failed source
		keeps  string   // a line of another source that must still read
	}{
		{"/rpc/status", "chain", []string{"height      ?\n", "interval    ? (asked over"}, "judges      53 active"},
		{"/capacity", "capacity", []string{"on chain    ?\n", "nodes       ? live, ? proven\n", "kits        ?\n", "judges      ? active, declared\n"}, "height      480,000"},
		{"/rest/cosmos/gov/v1/proposals", "proposals", []string{"proposals   ?\n"}, "season      day 27"},
		{"/final-season/v1/status", "season", []string{"season      ?\n", "ungraded    ?\n"}, "proposals   1 in their voting period"},
		{"/rest/dendra/jobs/v1/params", "jobs-params", []string{"min kit     ?\n"}, "season      day 27"},
		{"/network-info.txt", "network-info", []string{"epoch       ?\n", "kit         version ?, floor ?"}, "on chain    127 registered"},
	}
	for _, c := range cases {
		t.Run(c.source, func(t *testing.T) {
			f := newNetFake(t)
			f.fail(c.path, 503)
			out, code := f.run(nil)
			if code != 1 {
				t.Errorf("a failed %s must exit 1, got %d", c.source, code)
			}
			for _, want := range append(c.shows, c.keeps, "unreadable  "+c.source+": GET ") {
				contains(t, c.source, out, want)
			}
			contains(t, c.source, out, "HTTP 503")
		})
	}
}

func TestNetworkBlockEndpointFailureKeepsTheHeight(t *testing.T) {
	f := newNetFake(t)
	f.fail("/rpc/block", 500)
	out, code := f.run(nil)
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	contains(t, "height", out, "height      480,000, block of")
	contains(t, "interval", out, "interval    ? (asked over the last 1,000 blocks)")
	contains(t, "reason", out, "unreadable  chain: GET ")
}

func TestNetworkNothingReachableExitsOneWithOnlyQuestionMarks(t *testing.T) {
	f := newNetFake(t)
	nc, err := loadNetConfig(f.env(nil))
	if err != nil {
		t.Fatal(err)
	}
	f.srv.Close() // every connection is refused
	var out bytes.Buffer
	a := newApp(nc.appConfig(), &out)
	a.now = func() time.Time { return netNow }
	if code := a.cmdNetwork(nc); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if strings.Contains(out.String(), "480,000") {
		t.Errorf("a figure from nowhere:\n%s", out.String())
	}
	if n := strings.Count(out.String(), "unreadable  "); n < 5 {
		t.Errorf("want a reason for each of the five sources, got %d:\n%s", n, out.String())
	}
}

// A title is the proposer's text: control characters never reach the terminal.
func TestNetworkProposalTitleIsCleaned(t *testing.T) {
	f := newNetFake(t)
	f.body("/rest/cosmos/gov/v1/proposals", `{"proposals":[{"id":"4","title":"a\u001b[2Jb","status":"PROPOSAL_STATUS_VOTING_PERIOD","voting_end_time":"2026-11-05T10:00:00Z"}]}`)
	out, _ := f.run(nil)
	if strings.ContainsRune(out, 0x1b) {
		t.Errorf("an escape character reached the output: %q", out)
	}
	contains(t, "title", out, `#4 "a [2Jb", ends 2026-11-05 10:00 UTC (0 s ago)`)
}

// The structure a later page reuses holds figures and times, and a reason for every unknown one.
func TestReadNetworkStructure(t *testing.T) {
	f := newNetFake(t)
	nc, err := loadNetConfig(f.env(nil))
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(nc.appConfig(), &bytes.Buffer{})
	a.now = func() time.Time { return netNow }
	n := a.readNetwork(t.Context(), nc)
	if fs := n.failures(); len(fs) != 0 {
		t.Fatalf("failures on a healthy network: %v", fs)
	}
	if n.Chain.Height.n != netHeight || n.Chain.Interval != 5060*time.Millisecond || n.Chain.Blocks != 1000 {
		t.Errorf("chain: %+v", n.Chain)
	}
	if n.Info.Epoch.n != 15 || n.Info.KitMin.n != 3 || n.Info.KitVersion.n != 4 {
		t.Errorf("info: %+v", n.Info)
	}
	if n.Capacity.Registered.n != 127 || n.Capacity.Present.n != 68 || n.Capacity.JudgesActive.n != 53 || len(n.Capacity.Kits) != 2 || n.Capacity.Kits[0].kit != 4 {
		t.Errorf("capacity: %+v", n.Capacity)
	}
	if len(n.Proposals.Voting) != 1 || n.Proposals.Voting[0].ID != "3" || !n.Proposals.Voting[0].EndsAt.Equal(time.Date(2026, 11, 5, 16, 8, 58, 609757314, time.UTC)) {
		t.Errorf("proposals: %+v", n.Proposals)
	}
	if n.Season.Day.n != 27 || n.Season.Ended.v || len(n.Season.Ungraded) != 3 {
		t.Errorf("season: %+v", n.Season)
	}
	// Every unknown figure has a reason: the output has a "?" exactly when it has an unreadable line.
	f.fail("/capacity", 500)
	n = a.readNetwork(t.Context(), nc)
	if len(n.failures()) == 0 || n.Capacity.Registered.ok {
		t.Errorf("a failed capacity read left no reason or a known figure: %+v", n.Capacity)
	}
}

// The command reads the public endpoints only: no state directory, no HOME, no file written.
func TestNetworkCommandTouchesNoDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(home)
	f := newNetFake(t)
	if _, code := f.run(nil); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("the command left files in the working directory: %v %v", entries, err)
	}
	// It loads without HOME, which the host configuration requires.
	if _, err := loadNetConfig(func(string) string { return "" }); err != nil {
		t.Errorf("the defaults alone must load: %v", err)
	}
}

// The defaults are the public addresses, so that the command works from any machine with no setting.
func TestNetworkDefaultsArePublic(t *testing.T) {
	nc, err := loadNetConfig(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	want := netConfig{
		rpc: "https://testnet-api.dendranetwork.com/rpc", rest: "https://testnet-api.dendranetwork.com/rest",
		capacity: "https://testnet-api.dendranetwork.com/capacity", info: "https://testnet-api.dendranetwork.com/network-info.txt",
		network: "testnet", programme: "https://testnet-api.dendranetwork.com/final-season/v1", window: 1000, readS: 20, stallS: 120,
	}
	if nc != want {
		t.Errorf("defaults\n got %+v\nwant %+v", nc, want)
	}
	env := map[string]string{setNetRPC: "http://127.0.0.1:26657/", setNetWindow: "50", setReadS: "5"}
	nc, err = loadNetConfig(func(k string) string { return env[k] })
	if err != nil || nc.rpc != "http://127.0.0.1:26657" || nc.window != 50 || nc.readS != 5 {
		t.Errorf("settings from the environment: %+v %v", nc, err)
	}
}

func TestNetworkConfigRefusals(t *testing.T) {
	for _, b := range []struct{ name, val string }{
		{setNetRPC, "rpc-without-scheme"}, {setNetREST, "ftp://x"}, {setNetCapacity, "x"}, {setNetInfo, "file:///etc/passwd"},
		{setProgramme, "x"}, {setNetWindow, "0"}, {setNetWindow, "many"}, {setReadS, "0"},
	} {
		env := map[string]string{b.name: b.val}
		if _, err := loadNetConfig(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%s=%q was accepted", b.name, b.val)
		}
	}
}

func TestParseNetworkInfo(t *testing.T) {
	got := parseNetworkInfo("# c\r\nA=1\r\n\r\nnot an assignment\r\nB = two \r\nA=3\r\n")
	if got["A"] != "3" || got["B"] != "two" || len(got) != 2 {
		t.Errorf("parsed %v", got)
	}
}

// The floor of x/jobs is its own line: a value of 4 reads as 4 whatever the network-info floor says, and the
// uint64 may arrive as a string (the gateway) or as a bare number.
func TestNetworkOnChainFloorIsDistinctFromNetworkInfoFloor(t *testing.T) {
	for _, body := range []string{`{"params":{"min_kit_version":"4"}}`, `{"params":{"min_kit_version":4}}`} {
		f := newNetFake(t)
		f.body("/rest/dendra/jobs/v1/params", body)
		out, code := f.run(nil)
		if code != 0 {
			t.Errorf("%s: exit %d", body, code)
		}
		contains(t, body, out, "min kit     4 (on-chain params.min_kit_version of x/jobs)\n")
		contains(t, body, out, "floor 3 from 2026-10-24 12:00 UTC\n") // network-info.txt stays at 3
	}
}
