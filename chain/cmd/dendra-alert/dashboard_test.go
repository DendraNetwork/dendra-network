package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// The dashboard against the fake of the public endpoints of network_test.go, through httptest only: no test
// opens a socket of its own, and none reaches the real addresses.

const dashListenAddr = "127.0.0.1:8787"

// dashClock is a clock that a test moves.
type dashClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *dashClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *dashClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type dashFixture struct {
	t     *testing.T
	fake  *netFake
	clock *dashClock
	d     *dashboard
}

func newDashFixture(t *testing.T, listen string) *dashFixture {
	t.Helper()
	fake := newNetFake(t)
	nc, err := loadNetConfig(fake.env(nil))
	if err != nil {
		t.Fatal(err)
	}
	ap, err := parseListen(listen)
	if err != nil {
		t.Fatal(err)
	}
	a := newApp(nc.appConfig(), &bytes.Buffer{})
	clock := &dashClock{t: netNow}
	a.now = clock.now
	return &dashFixture{t: t, fake: fake, clock: clock, d: newDashboard(a, nc, ap)}
}

func (x *dashFixture) do(method, target, host string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	x.d.ServeHTTP(rec, req)
	return rec
}

func (x *dashFixture) get(target string) *httptest.ResponseRecorder {
	return x.do(http.MethodGet, target, dashListenAddr)
}

// readings counts the readings of the network the fake has served: each one asks /rpc/status once.
func (x *dashFixture) readings() int {
	x.fake.mu.Lock()
	defer x.fake.mu.Unlock()
	n := 0
	for _, c := range x.fake.calls {
		if strings.HasPrefix(c, "GET /rpc/status") {
			n++
		}
	}
	return n
}

func (x *dashFixture) calls() int {
	x.fake.mu.Lock()
	defer x.fake.mu.Unlock()
	return len(x.fake.calls)
}

// apiJSON decodes /api/network into generic values, so that a test reads the wire form and not a Go type.
func (x *dashFixture) apiJSON() map[string]any {
	x.t.Helper()
	rec := x.get("/api/network")
	if rec.Code != 200 {
		x.t.Fatalf("/api/network answered %d: %s", rec.Code, rec.Body)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		x.t.Fatalf("/api/network is not JSON: %v\n%s", err, rec.Body)
	}
	return m
}

// at walks a path of object keys.
func at(t *testing.T, m map[string]any, path ...string) any {
	t.Helper()
	var v any = m
	for _, k := range path {
		o, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("%v: %q is not under an object", path, k)
		}
		if v, ok = o[k]; !ok {
			t.Fatalf("%v: the key %q is missing in %v", path, k, o)
		}
	}
	return v
}

func TestDashboardListenRefusals(t *testing.T) {
	for _, c := range []struct {
		addr string
		ok   bool
		why  string
	}{
		{"127.0.0.1:8787", true, "the default"},
		{"127.0.0.1:1", true, "lowest port"},
		{"127.0.0.1:65535", true, "highest port"},
		{"127.5.6.7:9000", true, "all of 127.0.0.0/8 is loopback"},
		{"[::1]:8787", true, "IPv6 loopback"},
		{"0.0.0.0:8787", false, "wildcard"},
		{"[::]:8787", false, "IPv6 wildcard"},
		{":8787", false, "no host means every interface"},
		{"192.168.1.20:8787", false, "private LAN address"},
		{"10.0.0.5:8787", false, "private address"},
		{"8.8.8.8:8787", false, "public address"},
		{"128.0.0.1:8787", false, "just outside 127.0.0.0/8"},
		{"[fe80::1]:8787", false, "link-local"},
		{"[2001:db8::1]:8787", false, "public IPv6"},
		{"[fe80::1%eth0]:8787", false, "zone"},
		{"[::1%lo]:8787", false, "loopback with a zone"},
		{"[::ffff:127.0.0.1]:8787", false, "IPv4 in IPv6 form"},
		{"[::ffff:192.168.1.5]:8787", false, "LAN address in IPv6 form"},
		{"localhost:8787", false, "host name, even the loopback one"},
		{"example.com:8787", false, "host name"},
		{"127.0.0.1.nip.io:8787", false, "host name that resolves to loopback"},
		{"127.0.0.1", false, "no port"},
		{"::1", false, "no port, bare IPv6"},
		{"127.0.0.1:", false, "empty port"},
		{"127.0.0.1:0", false, "port 0"},
		{"127.0.0.1:65536", false, "port too high"},
		{"127.0.0.1:-1", false, "negative port"},
		{"127.0.0.1:http", false, "named port"},
		{"", false, "empty"},
	} {
		ap, err := parseListen(c.addr)
		switch {
		case c.ok && err != nil:
			t.Errorf("%q (%s) was refused: %v", c.addr, c.why, err)
		case !c.ok && err == nil:
			t.Errorf("%q (%s) was accepted as %s", c.addr, c.why, ap)
		}
	}
}

// setupDashboard refuses before it listens: it never returns a dashboard for an address that is not loopback.
func TestDashboardSetup(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	refused := []struct {
		name string
		args []string
		env  map[string]string
		msg  string
	}{
		{"wildcard option", []string{"--listen", "0.0.0.0:8787"}, nil, "not a loopback"},
		{"host name option", []string{"--listen=localhost:8787"}, nil, "host name"},
		{"LAN setting", nil, map[string]string{setDashListen: "192.168.1.5:8787"}, "not a loopback"},
		{"host name setting", nil, map[string]string{setDashListen: "dashboard.example:80"}, "host name"},
		{"option over a good setting", []string{"--listen", "10.1.1.1:80"}, map[string]string{setDashListen: dashListenAddr}, "not a loopback"},
		{"empty option over a good setting", []string{"--listen="}, map[string]string{setDashListen: dashListenAddr}, "listen address"},
		{"unknown option", []string{"--bind", "127.0.0.1:1"}, nil, "bind"},
		{"extra argument", []string{"--listen", dashListenAddr, "now"}, nil, "no argument"},
		{"bad network setting", nil, map[string]string{setNetWindow: "0"}, setNetWindow},
	}
	for _, c := range refused {
		t.Run(c.name, func(t *testing.T) {
			var errw bytes.Buffer
			d, _, code := setupDashboard(c.args, env(c.env), &errw)
			if d != nil || code != 2 {
				t.Fatalf("dashboard %v, exit %d; want none and 2", d, code)
			}
			contains(t, c.name, errw.String(), c.msg)
		})
	}

	ok := []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"default", nil, nil, "127.0.0.1:8787"},
		{"setting", nil, map[string]string{setDashListen: "127.0.0.1:9001"}, "127.0.0.1:9001"},
		{"option over setting", []string{"--listen", "[::1]:9002"}, map[string]string{setDashListen: "127.0.0.1:9001"}, "[::1]:9002"},
	}
	for _, c := range ok {
		t.Run(c.name, func(t *testing.T) {
			var errw bytes.Buffer
			d, ap, code := setupDashboard(c.args, env(c.env), &errw)
			if d == nil || code != 0 || ap.String() != c.want || d.listen != c.want {
				t.Fatalf("dashboard %v, listen %v, exit %d (%s); want %s", d != nil, ap, code, errw.String(), c.want)
			}
		})
	}
}

func TestDashboardRefusesAForeignHost(t *testing.T) {
	x := newDashFixture(t, dashListenAddr)
	for _, host := range []string{
		"evil.example", "evil.example:8787", "127.0.0.1", "127.0.0.1:8788", "localhost:8787", "[::1]:8787",
		"127.0.0.1:8787.evil.example", "127.0.0.1:8787, evil.example", "0.0.0.0:8787", "",
	} {
		for _, target := range []string{"/", "/api/network"} {
			if rec := x.do(http.MethodGet, target, host); rec.Code != http.StatusForbidden {
				t.Errorf("GET %s with Host %q answered %d, want 403", target, host, rec.Code)
			}
		}
	}
	if n := x.calls(); n != 0 {
		t.Errorf("a refused host caused %d calls to the endpoints", n)
	}
	for _, host := range []string{dashListenAddr, "127.0.0.1:8787"} {
		if rec := x.do(http.MethodGet, "/", host); rec.Code != 200 {
			t.Errorf("the listen address as Host %q answered %d", host, rec.Code)
		}
	}
	// The listen address is the Host for IPv6 as well.
	v6 := newDashFixture(t, "[::1]:8787")
	if rec := v6.do(http.MethodGet, "/", "[::1]:8787"); rec.Code != 200 {
		t.Errorf("[::1]:8787 as Host answered %d", rec.Code)
	}
	if rec := v6.do(http.MethodGet, "/", "127.0.0.1:8787"); rec.Code != http.StatusForbidden {
		t.Errorf("another address as Host answered %d, want 403", rec.Code)
	}
}

func TestDashboardMethods(t *testing.T) {
	x := newDashFixture(t, dashListenAddr)
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions,
		http.MethodTrace, "PROPFIND"} {
		for _, target := range []string{"/", "/api/network", "/other"} {
			rec := x.do(m, target, dashListenAddr)
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s answered %d, want 405", m, target, rec.Code)
			}
			if rec.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s: Allow is %q", m, target, rec.Header().Get("Allow"))
			}
		}
	}
	if n := x.calls(); n != 0 {
		t.Errorf("a refused method caused %d calls to the endpoints", n)
	}
	for _, target := range []string{"/", "/api/network"} {
		if rec := x.do(http.MethodGet, target, dashListenAddr); rec.Code != 200 || rec.Body.Len() == 0 {
			t.Errorf("GET %s answered %d with %d bytes", target, rec.Code, rec.Body.Len())
		}
		// The server drops the body of a HEAD answer on the wire; the handler must not fail on it.
		if rec := x.do(http.MethodHead, target, dashListenAddr); rec.Code != 200 {
			t.Errorf("HEAD %s answered %d", target, rec.Code)
		}
	}
	if rec := x.get("/nothing-here"); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown path answered %d, want 404", rec.Code)
	}
	if rec := x.get("/api/network/extra"); rec.Code != http.StatusNotFound {
		t.Errorf("a sub-path answered %d, want 404", rec.Code)
	}
}

func TestDashboardHeaders(t *testing.T) {
	x := newDashFixture(t, dashListenAddr)
	want := map[string]string{
		"Content-Security-Policy": "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
	}
	answers := map[string]*httptest.ResponseRecorder{
		"page":            x.get("/"),
		"api":             x.get("/api/network"),
		"not found":       x.get("/nothing-here"),
		"wrong method":    x.do(http.MethodPost, "/", dashListenAddr),
		"wrong host":      x.do(http.MethodGet, "/", "evil.example"),
		"head of the api": x.do(http.MethodHead, "/api/network", dashListenAddr),
	}
	for name, rec := range answers {
		for k, v := range want {
			if got := rec.Header().Get(k); got != v {
				t.Errorf("%s: %s is %q, want %q", name, k, got, v)
			}
		}
		if c := rec.Header().Values("Set-Cookie"); len(c) != 0 {
			t.Errorf("%s sets a cookie: %v", name, c)
		}
	}
	if ct := answers["page"].Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("the page is served as %q", ct)
	}
	if ct := answers["api"].Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("the API is served as %q", ct)
	}
}

func TestDashboardCachesOneReading(t *testing.T) {
	x := newDashFixture(t, dashListenAddr)
	x.get("/api/network")
	first := x.readings()
	if first != 1 {
		t.Fatalf("the first request made %d readings, want 1", first)
	}
	callsAfterFirst := x.calls()
	x.get("/api/network")
	x.do(http.MethodHead, "/api/network", dashListenAddr)
	x.get("/")
	if x.readings() != 1 || x.calls() != callsAfterFirst {
		t.Errorf("requests in the same second made %d readings and %d calls (first reading: %d calls)", x.readings(), x.calls(), callsAfterFirst)
	}
	x.clock.advance(29 * time.Second)
	x.get("/api/network")
	if x.readings() != 1 {
		t.Errorf("a reading 29 s old was not served from the cache (%d readings)", x.readings())
	}
	x.clock.advance(time.Second) // 30 s after the first reading
	x.get("/api/network")
	if x.readings() != 2 {
		t.Errorf("a reading 30 s old was served again (%d readings)", x.readings())
	}
	x.get("/api/network")
	if x.readings() != 2 {
		t.Errorf("the second reading was not kept (%d readings)", x.readings())
	}
	// A clock that went back is not a reason to trust the reading.
	x.clock.advance(-time.Hour)
	x.get("/api/network")
	if x.readings() != 3 {
		t.Errorf("a reading dated after the clock was served (%d readings)", x.readings())
	}
}

func TestDashboardCacheSharesAReadingBetweenTabs(t *testing.T) {
	x := newDashFixture(t, dashListenAddr)
	var wg sync.WaitGroup
	bodies := make([]string, 12)
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bodies[i] = x.get("/api/network").Body.String()
		}()
	}
	wg.Wait()
	if x.readings() != 1 {
		t.Errorf("twelve tabs at once made %d readings, want 1", x.readings())
	}
	for _, b := range bodies {
		if b != bodies[0] {
			t.Fatal("tabs got different readings")
		}
	}
}

// The page of the cache is the page of the command: each line of the API is a line of "dendra-alert network".
func TestDashboardLinesAreTheLinesOfTheNetworkCommand(t *testing.T) {
	x := newDashFixture(t, dashListenAddr)
	m := x.apiJSON()
	var got []string
	for _, l := range at(t, m, "lines").([]any) {
		o := l.(map[string]any)
		got = append(got, fmt.Sprintf("%-11s %s", o["name"], o["value"]))
	}
	want := strings.Split(strings.TrimSuffix(healthyOutput, "\n"), "\n")[1:] // the first line is the read time
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines differ.\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if at(t, m, "read_at") != "2026-11-05T10:00:00Z" || at(t, m, "complete") != true {
		t.Errorf("read_at %v, complete %v", at(t, m, "read_at"), at(t, m, "complete"))
	}
	if v := at(t, m, "chain", "height"); fmt.Sprint(v) != "map[known:true value:480000]" {
		t.Errorf("height is %v", v)
	}
	if v, ok := at(t, m, "chain", "interval_seconds").(float64); !ok || v < 5.06-1e-9 || v > 5.06+1e-9 {
		t.Errorf("interval_seconds is %v", v)
	}
	if v := at(t, m, "min_kit_version", "value"); v != float64(4) {
		t.Errorf("min_kit_version is %v", v)
	}
	if v := at(t, m, "capacity", "kits").([]any); len(v) != 2 || fmt.Sprint(v[0]) != "map[kit:4 nodes:map[known:true value:57]]" {
		t.Errorf("kits are %v", v)
	}
	if v := at(t, m, "season", "ungraded_ranked_days"); fmt.Sprint(v) != "[0 1 6]" {
		t.Errorf("ungraded days are %v", v)
	}
}

func TestDashboardActiveMiners(t *testing.T) {
	for name, data := range map[string]struct {
		onchain, value string
		unknown        bool
	}{
		"read":       {`{"measured":true,"registered":77,"present":25}`, "25", false},
		"unreadable": {`{"measured":true,"registered":77}`, "?", true},
	} {
		t.Run(name, func(t *testing.T) {
			const base = "https://fixture.invalid"
			nc := netConfig{capacity: base + "/capacity"}
			a := newApp(nc.appConfig(), io.Discard)
			a.client.Transport = boardWorkloadTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/capacity" {
					return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				body := `{"onchain":` + data.onchain + `,"verified":{"judge_roles":{},"kit_versions":{}}}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			ap, err := parseListen(dashListenAddr)
			if err != nil {
				t.Fatal(err)
			}
			x := dashFixture{t: t, d: newDashboard(a, nc, ap)}
			m := x.apiJSON()
			if _, found := at(t, m, "capacity").(map[string]any)["registered"]; found {
				t.Error("dashboard publishes the registered total")
			}
			for _, line := range at(t, m, "lines").([]any) {
				l := line.(map[string]any)
				if l["name"] == "active miners" {
					if l["value"] != data.value || l["unknown"] != data.unknown {
						t.Errorf("active miners: %v", l)
					}
					return
				}
			}
			t.Error("dashboard is missing the active miners line")
		})
	}
}

// Omitted zero fields and an unread source keep distinct values in the dashboard.
func TestDashboardJSONKeepsUnknownDistinctFromZero(t *testing.T) {
	known0 := map[string]any{"known": true, "value": float64(0)}
	unknown := map[string]any{"known": false, "value": nil}
	same := func(t *testing.T, what string, got, want any) {
		t.Helper()
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s is %v, want %v", what, got, want)
		}
	}

	t.Run("omitted fields are zeros", func(t *testing.T) {
		x := newDashFixture(t, dashListenAddr)
		x.fake.body("/capacity", `{"onchain":{"measured":true,"present":0},"verified":{"judge_roles":{}}}`)
		x.fake.body("/final-season/v1/status", `{"rules":{"end_time":"2026-11-08T00:00:00Z"},"ungraded_ranked_days":[]}`)
		x.fake.body("/rest/cosmos/gov/v1/proposals", `{}`)
		x.fake.body("/rest/dendra/jobs/v1/params", `{"params":{"min_stake":"1000000"}}`)
		x.fake.body("/network-info.txt", "CONSENSUS_EPOCH=15\n")
		m := x.apiJSON()
		if at(t, m, "complete") != true {
			t.Errorf("omitted fields must read in full: %v", at(t, m, "unreadable"))
		}
		for _, p := range [][]string{{"capacity", "live_nodes"}, {"capacity", "proven_nodes"},
			{"capacity", "present"}, {"capacity", "judges_active"}, {"min_kit_version"}, {"season", "day"},
			{"info", "kit_version"}, {"info", "kit_min"}} {
			same(t, strings.Join(p, "."), at(t, m, p...), known0)
		}
		same(t, "kits", at(t, m, "capacity", "kits"), []any{})
		same(t, "ended", at(t, m, "season", "ended"), false)
		same(t, "ungraded days", at(t, m, "season", "ungraded_ranked_days"), []any{})
		same(t, "kit_deadline", at(t, m, "info", "kit_deadline"), map[string]any{"known": true, "value": nil})
	})

	t.Run("a failed capacity feed is unknown, not 0", func(t *testing.T) {
		x := newDashFixture(t, dashListenAddr)
		x.fake.fail("/capacity", 503)
		rec := x.get("/api/network")
		var m map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if at(t, m, "complete") != false {
			t.Error("complete must be false")
		}
		for _, p := range [][]string{{"capacity", "live_nodes"}, {"capacity", "proven_nodes"},
			{"capacity", "present"}, {"capacity", "judges_active"}} {
			same(t, strings.Join(p, "."), at(t, m, p...), unknown)
		}
		same(t, "kits", at(t, m, "capacity", "kits"), nil)
		// The sources that answered keep their figures.
		same(t, "height", at(t, m, "chain", "height", "value"), float64(480000))
		fails := at(t, m, "unreadable").([]any)
		if len(fails) != 1 || fmt.Sprint(fails[0].(map[string]any)["source"]) != "capacity" ||
			!strings.Contains(fmt.Sprint(fails[0]), "HTTP 503") {
			t.Errorf("unreadable is %v", fails)
		}
		// No figure of the failed source is written as a zero value on the wire.
		if strings.Contains(rec.Body.String(), `"known":false,"value":0`) {
			t.Error("an unknown figure carries a 0")
		}
	})

	t.Run("nothing reachable", func(t *testing.T) {
		x := newDashFixture(t, dashListenAddr)
		for _, p := range []string{"/rpc/status", "/capacity", "/network-info.txt", "/rest/cosmos/gov/v1/proposals",
			"/final-season/v1/status", "/rest/dendra/jobs/v1/params"} {
			x.fake.fail(p, 500)
		}
		m := x.apiJSON()
		same(t, "height", at(t, m, "chain", "height"), unknown)
		same(t, "block_time", at(t, m, "chain", "block_time"), unknown)
		same(t, "interval_seconds", at(t, m, "chain", "interval_seconds"), nil)
		same(t, "epoch", at(t, m, "info", "epoch"), unknown)
		same(t, "min kit", at(t, m, "min_kit_version"), unknown)
		same(t, "day", at(t, m, "season", "day"), unknown)
		same(t, "ended", at(t, m, "season", "ended"), nil)
		same(t, "ungraded days", at(t, m, "season", "ungraded_ranked_days"), nil)
		same(t, "proposals read", at(t, m, "proposals", "read"), false)
		if n := len(at(t, m, "unreadable").([]any)); n != 6 {
			t.Errorf("%d unreadable sources, want 6", n)
		}
	})

	t.Run("a deadline that does not read is unknown, none announced is not", func(t *testing.T) {
		x := newDashFixture(t, dashListenAddr)
		x.fake.body("/network-info.txt", "CONSENSUS_EPOCH=15\nKIT_MIN=3\nKIT_DEADLINE=tomorrow\n")
		m := x.apiJSON()
		same(t, "bad deadline", at(t, m, "info", "kit_deadline"), map[string]any{"known": false, "value": nil})
		for _, l := range at(t, m, "lines").([]any) {
			if o := l.(map[string]any); o["name"] == "kit" && o["unknown"] != true {
				t.Errorf("the kit line holds a deadline that does not read and is not marked unknown: %v", o)
			}
		}
		x.clock.advance(time.Minute)
		x.fake.body("/network-info.txt", "CONSENSUS_EPOCH=15\nKIT_MIN=3\n")
		same(t, "no deadline", at(t, x.apiJSON(), "info", "kit_deadline"), map[string]any{"known": true, "value": nil})
	})
}

// A line is marked unknown from the state of the reading. Cross-check it against the "?" the command prints,
// over the cases of the network tests, and require a reason on every unknown line.
func TestDashboardUnknownMarksFollowTheQuestionMarks(t *testing.T) {
	cases := []struct {
		name, path, body string
	}{
		{"healthy", "", ""},
		{"registry did not measure the chain", "/capacity", `{"live_nodes":3,"onchain":{"measured":false},"verified":{"live_nodes":3,"judge_roles":{"active":1},"kit_versions":{"4":3}}}`},
		{"null judge section", "/capacity", `{"live_nodes":3,"onchain":{"measured":true,"present":0},"verified":{"live_nodes":3,"judge_roles":null,"kit_versions":{"4":3}}}`},
		{"null live nodes", "/capacity", `{"live_nodes":null,"onchain":{"measured":true,"present":0},"verified":{"live_nodes":3,"judge_roles":{},"kit_versions":{"4":3}}}`},
		{"null kit count", "/capacity", `{"live_nodes":3,"onchain":{"measured":true,"present":0},"verified":{"live_nodes":3,"judge_roles":{},"kit_versions":{"4":null}}}`},
		{"kit key not a number", "/capacity", `{"live_nodes":3,"onchain":{"measured":true,"present":0},"verified":{"live_nodes":3,"judge_roles":{},"kit_versions":{"x":3}}}`},
		{"null ended", "/final-season/v1/status", `{"day":3,"ended":null,"rules":{"end_time":"2026-11-08T00:00:00Z"},"ungraded_ranked_days":[]}`},
		{"null day", "/final-season/v1/status", `{"day":null,"ended":false,"rules":{"end_time":"2026-11-08T00:00:00Z"},"ungraded_ranked_days":[]}`},
		{"no end time", "/final-season/v1/status", `{"day":3,"ended":false,"ungraded_ranked_days":[]}`},
		{"ungraded list absent", "/final-season/v1/status", `{"day":3,"ended":false,"rules":{"end_time":"2026-11-08T00:00:00Z"}}`},
		{"proposal of another status", "/rest/cosmos/gov/v1/proposals", `{"proposals":[{"id":"9","title":"t","status":"PROPOSAL_STATUS_PASSED","voting_end_time":"2026-11-05T16:00:00Z"}]}`},
		{"proposal without end time", "/rest/cosmos/gov/v1/proposals", `{"proposals":[{"id":"9","title":"t","status":"PROPOSAL_STATUS_VOTING_PERIOD"}]}`},
		{"more than one page", "/rest/cosmos/gov/v1/proposals", `{"proposals":[],"pagination":{"next_key":"AAEC"}}`},
		{"floor not a number", "/rest/dendra/jobs/v1/params", `{"params":{"min_kit_version":"four"}}`},
		{"epoch not digits", "/network-info.txt", "CONSENSUS_EPOCH=fifteen\n"},
		{"kit floor not a number", "/network-info.txt", "CONSENSUS_EPOCH=15\nKIT_MIN=03\n"},
		{"block 1000 back is another block", "/rpc/block", blockJSON(7, netLatest.Format(time.RFC3339Nano))},
		{"failed status", "/rpc/status", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			x := newDashFixture(t, dashListenAddr)
			switch {
			case c.path == "":
			case c.body == "":
				x.fake.fail(c.path, 503)
			default:
				x.fake.body(c.path, c.body)
			}
			m := x.apiJSON()
			lines := at(t, m, "lines").([]any)
			if len(lines) == 0 {
				t.Fatal("no line")
			}
			unknown := 0
			for _, l := range lines {
				o := l.(map[string]any)
				marked, _ := o["unknown"].(bool)
				printed := strings.Contains(fmt.Sprint(o["value"]), "?")
				if marked != printed {
					t.Errorf("line %q %q: unknown is %v, but the command prints a question mark: %v", o["name"], o["value"], marked, printed)
				}
				reasons := o["reasons"].([]any)
				if marked {
					unknown++
					if len(reasons) == 0 {
						t.Errorf("line %q is unknown with no reason", o["name"])
					}
				} else if len(reasons) != 0 {
					t.Errorf("line %q is known and carries reasons %v", o["name"], reasons)
				}
			}
			if complete := at(t, m, "complete") == true; complete != (unknown == 0) {
				t.Errorf("complete is %v with %d unknown lines (unreadable: %v)", complete, unknown, at(t, m, "unreadable"))
			}
		})
	}
}

// A height whose block time does not parse prints no question mark, yet the line misses a figure.
func TestDashboardHeightWithoutBlockTimeIsMarkedUnknown(t *testing.T) {
	x := newDashFixture(t, dashListenAddr)
	x.fake.body("/rpc/status", rpcJSON("480000", "not-a-time", false))
	m := x.apiJSON()
	found := false
	for _, l := range at(t, m, "lines").([]any) {
		if o := l.(map[string]any); o["name"] == "height" {
			found = true
			if o["unknown"] != true || len(o["reasons"].([]any)) == 0 {
				t.Errorf("the height line is not marked unknown with a reason: %v", o)
			}
		}
	}
	if !found || at(t, m, "complete") != false {
		t.Errorf("height line found: %v, complete: %v", found, at(t, m, "complete"))
	}
}

func TestDashboardPageHasNoExternalReference(t *testing.T) {
	x := newDashFixture(t, dashListenAddr)
	rec := x.get("/")
	page := rec.Body.String()
	for _, c := range []struct{ re, what string }{
		{`(?i)https?:`, "an absolute URL"},
		{`//`, "a protocol-relative URL or a line comment"},
		{`(?i)\burl\(`, "a CSS url()"},
		{`(?i)@import`, "a CSS import"},
		{`(?i)@font-face`, "a font file"},
		{`(?i)<link\b`, "a link element"},
		{`(?i)<(img|iframe|object|embed|audio|video|source|form|base)\b`, "an element that loads or posts"},
		{`(?i)\b(src|href|action|srcset|poster)\s*=`, "an attribute that loads or posts"},
		{`(?i)<script[^>]*\bsrc`, "an external script"},
		{`(?i)\b(cookie|localStorage|sessionStorage|indexedDB|caches|serviceWorker)\b`, "a cookie or a storage"},
		{`(?i)\b(XMLHttpRequest|WebSocket|EventSource|sendBeacon|postMessage|eval|innerHTML|insertAdjacentHTML|document\.write)\b`, "a call outside the plan"},
	} {
		if m := regexp.MustCompile(c.re).FindString(page); m != "" {
			t.Errorf("the page holds %s: %q", c.what, m)
		}
	}
	// The only address the page calls is its own API, every 60 s.
	for _, want := range []string{"'/api/network'", "REFRESH_MS = 60000", "textContent", "unknown"} {
		contains(t, "page", page, want)
	}
	if got := regexp.MustCompile(`fetch\(`).FindAllString(page, -1); len(got) != 1 {
		t.Errorf("the page makes %d fetch calls, want 1", len(got))
	}
}

func TestDashboardWritesNothing(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", "")
	t.Chdir(home)
	x := newDashFixture(t, dashListenAddr)
	x.get("/")
	x.get("/api/network")
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("the dashboard left files in the working directory: %v %v", entries, err)
	}
	// It starts with no HOME and no state directory, which the host configuration requires.
	if _, _, code := setupDashboard(nil, func(string) string { return "" }, &bytes.Buffer{}); code != 0 {
		t.Errorf("the defaults alone must set up the dashboard, exit %d", code)
	}
}

func TestDashboardHelpListsItsSetting(t *testing.T) {
	var b bytes.Buffer
	usage(&b)
	for _, want := range []string{"dashboard", setDashListen, dashDefaultListen, "--listen"} {
		contains(t, "help", b.String(), want)
	}
}
