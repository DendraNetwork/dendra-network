package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The dashboard command serves the state of the public testnet to the owner's own browser. It is started by
// hand, listens on a loopback address only, reads the same public endpoints as the network command through the
// same code (readNetwork), and writes nothing: no state directory, no file, no cookie, no storage. One reading
// is kept for at most dashCacheMax, so that several open tabs make one set of calls to the public endpoints.

const (
	setDashListen     = "DENDRA_ALERT_DASH_LISTEN"
	dashDefaultListen = "127.0.0.1:8787"

	// dashCacheMax is the longest a reading is served. A request that finds it that old, or older, reads again.
	dashCacheMax = 30 * time.Second

	// dashCSP lets the page run its own inline script and style and call only this server.
	dashCSP = "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'"
)

// dashSettingDefs are the settings only the dashboard command reads. It also reads the settings of the
// network command, from the environment, because it makes the same readings.
var dashSettingDefs = []setting{
	{setDashListen, dashDefaultListen, "address the dashboard listens on; loopback only (127.0.0.0/8 or ::1), as an IP address and a port"},
}

// parseListen accepts only an IP address of 127.0.0.0/8 or ::1 with a port. A host name is refused, since it
// can resolve to any address, and so is the wildcard address.
func parseListen(s string) (netip.AddrPort, error) {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("listen address %q must be an IP address and a port, like 127.0.0.1:8787 (%v)", s, err)
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.AddrPort{}, fmt.Errorf("listen address %q: %q is a host name or not an address; only an IP address of 127.0.0.0/8 or ::1 is accepted", s, host)
	}
	switch {
	case addr.Zone() != "":
		return netip.AddrPort{}, fmt.Errorf("listen address %q carries a zone; only 127.0.0.0/8 or ::1 is accepted", s)
	case addr.Is4In6():
		return netip.AddrPort{}, fmt.Errorf("listen address %q is an IPv4 address written in IPv6 form; write it as %s", s, addr.Unmap())
	case !addr.IsLoopback():
		return netip.AddrPort{}, fmt.Errorf("listen address %q is not a loopback address; only 127.0.0.0/8 or ::1 is accepted", s)
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p < 1 {
		return netip.AddrPort{}, fmt.Errorf("listen address %q: the port must be a whole number from 1 to 65535", s)
	}
	return netip.AddrPortFrom(addr, uint16(p)), nil
}

// dashboard holds the reading kept for the next request. The mutex is held during a reading, so that requests
// that arrive meanwhile wait for it and share its result.
type dashboard struct {
	a      *app
	nc     netConfig
	listen string // the canonical listen address, which a Host header must equal

	mu     sync.Mutex
	have   bool
	cached networkState
}

func newDashboard(a *app, nc netConfig, listen netip.AddrPort) *dashboard {
	return &dashboard{a: a, nc: nc, listen: listen.String()}
}

// network gives the reading, from the cache while it is younger than dashCacheMax. The age runs from the
// start of the reading, and a clock that went back counts as a stale reading.
func (d *dashboard) network() networkState {
	d.mu.Lock()
	defer d.mu.Unlock()
	if age := d.a.now().Sub(d.cached.At); d.have && age >= 0 && age < dashCacheMax {
		return d.cached
	}
	// The reading does not follow the request: a tab closed meanwhile must not cancel what the others wait for.
	ctx, cancel := context.WithTimeout(context.Background(), boardBudget(d.nc.readS))
	defer cancel()
	d.cached, d.have = d.a.readNetwork(ctx, d.nc), true
	return d.cached
}

func (d *dashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", dashCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	// A page of another site that resolves its name to this address sends its own name as Host.
	if !strings.EqualFold(r.Host, d.listen) {
		http.Error(w, "forbidden: the Host header is not the listen address", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.Path {
	case "/":
		h.Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, dashPage)
	case "/api/network":
		b, err := json.Marshal(dashView(d.network()))
		if err != nil {
			http.Error(w, "cannot encode the reading", http.StatusInternalServerError)
			return
		}
		h.Set("Content-Type", "application/json; charset=utf-8")
		w.Write(b)
	default:
		http.NotFound(w, r)
	}
}

// ------------------------------------------------------------------------------------------ JSON view

// dashFig is a figure of the API. Known false means the source could not give it and value is null; a known
// figure of 0 is {"known":true,"value":0}. The two are never the same.
type dashFig struct {
	Known bool   `json:"known"`
	Value *int64 `json:"value"`
}

func figView(f fig) dashFig {
	if !f.ok {
		return dashFig{}
	}
	v := f.n
	return dashFig{Known: true, Value: &v}
}

// dashTime is an instant of the API in RFC 3339, UTC. Known false means unknown. Known true with a null value
// means the feed announces no such instant.
type dashTime struct {
	Known bool    `json:"known"`
	Value *string `json:"value"`
}

func timeView(t time.Time, unknown bool) dashTime {
	if unknown {
		return dashTime{}
	}
	if t.IsZero() {
		return dashTime{Known: true}
	}
	s := t.UTC().Format(time.RFC3339)
	return dashTime{Known: true, Value: &s}
}

type dashLine struct {
	Name    string   `json:"name"` // empty on a continuation line
	Value   string   `json:"value"`
	Unknown bool     `json:"unknown"`
	Defect  string   `json:"defect"` // what is wrong with the figure; empty when nothing is
	Source  string   `json:"source"`
	Reasons []string `json:"reasons"` // why the source is unreadable; empty when the line is known
}

type dashFailure struct {
	Source string `json:"source"`
	Reason string `json:"reason"`
}

type dashChain struct {
	Height          dashFig  `json:"height"`
	BlockTime       dashTime `json:"block_time"`
	IntervalSeconds *float64 `json:"interval_seconds"` // null while the interval is unknown
	IntervalBlocks  dashFig  `json:"interval_blocks"`
	FromHeight      dashFig  `json:"from_height"`
}

type dashInfo struct {
	Epoch       dashFig  `json:"epoch"`
	KitVersion  dashFig  `json:"kit_version"` // value 0: none announced
	KitMin      dashFig  `json:"kit_min"`     // value 0: none announced
	KitDeadline dashTime `json:"kit_deadline"`
}

type dashKit struct {
	Kit   int     `json:"kit"`
	Nodes dashFig `json:"nodes"`
}

type dashCapacity struct {
	LiveNodes    dashFig    `json:"live_nodes"`
	ProvenNodes  dashFig    `json:"proven_nodes"`
	Registered   dashFig    `json:"registered"`
	Present      dashFig    `json:"present"`
	JudgesActive dashFig    `json:"judges_active"`
	Kits         *[]dashKit `json:"kits"` // null while unknown; [] when no node is proven
}

type dashProposal struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	EndsAt    dashTime `json:"ends_at"`
	Expedited bool     `json:"expedited"`
}

type dashProposals struct {
	Read   bool           `json:"read"` // the list was read in full
	Voting []dashProposal `json:"voting"`
}

type dashSeason struct {
	Day      dashFig  `json:"day"`
	Ended    *bool    `json:"ended"` // null while unknown
	EndsAt   dashTime `json:"ends_at"`
	Ungraded *[]int   `json:"ungraded_ranked_days"` // null while unknown; [] when none
}

// dashNetwork is the body of /api/network.
type dashNetwork struct {
	ReadAt       string        `json:"read_at"`
	Complete     bool          `json:"complete"` // every source was read in full
	WindowBlocks int64         `json:"window_blocks"`
	Lines        []dashLine    `json:"lines"`
	Chain        dashChain     `json:"chain"`
	Info         dashInfo      `json:"info"`
	MinKit       dashFig       `json:"min_kit_version"` // the on-chain floor of x/jobs; value 0: no floor
	Capacity     dashCapacity  `json:"capacity"`
	Proposals    dashProposals `json:"proposals"`
	Season       dashSeason    `json:"season"`
	Unreadable   []dashFailure `json:"unreadable"`
	Defects      []dashFailure `json:"defects"` // lines that read a wrong figure; source is the name of the line
}

func dashView(n networkState) dashNetwork {
	fails, defects := n.failures(), n.defects()
	out := dashNetwork{
		ReadAt: n.At.UTC().Format(time.RFC3339), Complete: len(fails) == 0 && len(defects) == 0, WindowBlocks: n.Window,
		Lines: []dashLine{}, Unreadable: []dashFailure{}, Defects: []dashFailure{},
	}
	for _, d := range defects {
		out.Defects = append(out.Defects, dashFailure{Source: d.name, Reason: d.err.Error()})
	}
	for _, f := range fails {
		out.Unreadable = append(out.Unreadable, dashFailure{Source: f.name, Reason: f.err.Error()})
	}
	for _, r := range n.rows() {
		l := dashLine{Name: r.name, Value: r.value, Unknown: r.unknown, Defect: r.defect, Source: r.source, Reasons: []string{}}
		if r.unknown {
			for _, f := range out.Unreadable {
				if f.Source == r.source {
					l.Reasons = append(l.Reasons, f.Reason)
				}
			}
		}
		out.Lines = append(out.Lines, l)
	}

	c := n.Chain
	out.Chain = dashChain{Height: figView(c.Height), BlockTime: timeView(c.BlockTime, c.BlockTime.IsZero()),
		IntervalBlocks: figView(fig{n: c.Blocks, ok: c.Blocks > 0}), FromHeight: figView(fig{n: c.FromHeight, ok: c.Blocks > 0})}
	if c.Blocks > 0 {
		s := c.Interval.Seconds()
		out.Chain.IntervalSeconds = &s
	}
	i := n.Info
	out.Info = dashInfo{Epoch: figView(i.Epoch), KitVersion: figView(i.KitVersion), KitMin: figView(i.KitMin),
		KitDeadline: timeView(i.KitDeadline, i.KitDeadlineBad)}
	out.MinKit = figView(n.Params.MinKitVersion)

	k := n.Capacity
	out.Capacity = dashCapacity{LiveNodes: figView(k.LiveNodes), ProvenNodes: figView(k.ProvenNodes),
		Registered: figView(k.Registered), Present: figView(k.Present), JudgesActive: figView(k.JudgesActive)}
	if k.KitsKnown {
		kits := []dashKit{}
		for _, kc := range k.Kits {
			kits = append(kits, dashKit{Kit: kc.kit, Nodes: figView(kc.n)})
		}
		out.Capacity.Kits = &kits
	}

	out.Proposals = dashProposals{Read: n.Proposals.Read, Voting: []dashProposal{}}
	for _, p := range n.Proposals.Voting {
		out.Proposals.Voting = append(out.Proposals.Voting, dashProposal{ID: p.ID, Title: p.Title,
			EndsAt: timeView(p.EndsAt, p.EndsAt.IsZero()), Expedited: p.Expedited})
	}

	s := n.Season
	out.Season = dashSeason{Day: figView(s.Day), EndsAt: timeView(s.EndsAt, s.EndsAt.IsZero())}
	if !s.Ended.null {
		ended := s.Ended.v
		out.Season.Ended = &ended
	}
	if s.UngradedKnown {
		days := append([]int{}, s.Ungraded...)
		out.Season.Ungraded = &days
	}
	return out
}

// ------------------------------------------------------------------------------------------------ command

// setupDashboard reads the options and the settings and builds the dashboard; it listens on nothing. When it
// returns no dashboard, the int is the exit code: 2 for an option or setting that is refused.
func setupDashboard(args []string, getenv func(string) string, errw io.Writer) (*dashboard, netip.AddrPort, int) {
	fs := flag.NewFlagSet("dashboard", flag.ContinueOnError)
	fs.SetOutput(errw)
	listenOpt := fs.String("listen", "", "address to listen on, an IP address of 127.0.0.0/8 or ::1 and a port (default "+dashDefaultListen+")")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, netip.AddrPort{}, 0
		}
		return nil, netip.AddrPort{}, 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(errw, "dendra-alert: not run: dashboard takes no argument but --listen")
		return nil, netip.AddrPort{}, 2
	}
	listen := getenv(setDashListen)
	if listen == "" {
		listen = dashDefaultListen
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			listen = *listenOpt // given on the command line, even when empty: an empty address is refused below
		}
	})
	ap, err := parseListen(listen)
	if err != nil {
		fmt.Fprintln(errw, "dendra-alert: not run:", err)
		return nil, netip.AddrPort{}, 2
	}
	nc, err := loadNetConfig(getenv)
	if err != nil {
		fmt.Fprintln(errw, "dendra-alert: not run:", err)
		return nil, netip.AddrPort{}, 2
	}
	return newDashboard(newApp(nc.appConfig(), io.Discard), nc, ap), ap, 0
}

// cmdDashboard serves until it is interrupted. Exit codes: 0 after an interrupt, 1 when the server fails,
// 2 when it is not run (option, setting, or an address that cannot be bound).
func cmdDashboard(args []string, getenv func(string) string, out, errw io.Writer) int {
	d, ap, code := setupDashboard(args, getenv, errw)
	if d == nil {
		return code
	}
	ln, err := net.Listen("tcp", ap.String())
	if err != nil {
		fmt.Fprintln(errw, "dendra-alert: not run:", err)
		return 2
	}
	defer ln.Close()
	if a, ok := ln.Addr().(*net.TCPAddr); !ok || !a.IP.IsLoopback() {
		fmt.Fprintf(errw, "dendra-alert: not run: the socket is on %s, which is not a loopback address\n", ln.Addr())
		return 2
	}
	srv := &http.Server{
		Handler:           d,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      boardBudget(d.nc.readS) + 30*time.Second, // a request may wait for a whole reading
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	fmt.Fprintf(out, "dendra-alert dashboard: open http://%s/ in a browser; it reads the public endpoints at most once every %d s; Ctrl-C stops it\n",
		d.listen, int(dashCacheMax/time.Second))
	err = srv.Serve(ln)
	stop()
	<-done
	if !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(errw, "dendra-alert: dashboard stopped:", err)
		return 1
	}
	return 0
}

// dashSettingsHelp lists the settings of the dashboard command with their defaults.
func dashSettingsHelp() string {
	var b strings.Builder
	for _, s := range dashSettingDefs {
		fmt.Fprintf(&b, "  %-38s %s\n      %s\n", s.name, s.def, s.doc)
	}
	return b.String()
}

// dashPage is the whole page. It holds no external address, font, cookie or storage; it fetches /api/network
// from the server it came from and draws the answer with textContent only.
const dashPage = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Dendra testnet</title>
<style>
:root { color-scheme: light dark; --bg: #f6f5f1; --fg: #1d2420; --muted: #5d6862; --line: #d9d6cc; --card: #ffffff; --warn-bg: #fff1d6; --warn-fg: #6b4300; --warn-line: #d9a441; }
@media (prefers-color-scheme: dark) { :root { --bg: #111715; --fg: #e4e9e5; --muted: #98a39c; --line: #2c3631; --card: #181f1c; --warn-bg: #3a2b0c; --warn-fg: #f1cf8a; --warn-line: #8a6a22; } }
* { box-sizing: border-box; }
body { margin: 0; padding: 24px 16px 48px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, sans-serif; }
main { max-width: 860px; margin: 0 auto; }
h1 { margin: 0 0 4px; font-size: 22px; font-weight: 600; }
.meta { margin: 0 0 16px; color: var(--muted); }
.banner { margin: 0 0 16px; padding: 10px 14px; border: 1px solid var(--warn-line); border-radius: 6px; background: var(--warn-bg); color: var(--warn-fg); }
.banner[hidden] { display: none; }
table { width: 100%; border-collapse: collapse; background: var(--card); border: 1px solid var(--line); border-radius: 6px; }
th, td { padding: 8px 12px; border-bottom: 1px solid var(--line); text-align: left; vertical-align: top; }
tr:last-child th, tr:last-child td { border-bottom: 0; }
th { width: 8.5em; font-weight: 600; color: var(--muted); white-space: nowrap; }
td { font-family: ui-monospace, monospace; font-size: 14px; overflow-wrap: anywhere; }
tr.unk td { border-left: 4px solid var(--warn-line); }
.badge { display: inline-block; margin-right: 8px; padding: 0 6px; border: 1px solid var(--warn-line); border-radius: 4px; background: var(--warn-bg); color: var(--warn-fg); font: 600 12px/18px system-ui, sans-serif; }
.why { margin: 4px 0 0; padding-left: 18px; color: var(--warn-fg); font: 13px/1.4 system-ui, sans-serif; }
h2 { margin: 24px 0 8px; font-size: 16px; }
ul.fail { margin: 0; padding-left: 20px; }
</style>
</head>
<body>
<main>
<h1>Dendra testnet</h1>
<p class="meta" id="meta">Reading...</p>
<p class="banner" id="banner" hidden></p>
<table><tbody id="rows"></tbody></table>
<h2 id="failh" hidden>Unreadable sources</h2>
<ul class="fail" id="fails"></ul>
<h2 id="defh" hidden>Defects</h2>
<ul class="fail" id="defs"></ul>
</main>
<script>
(function () {
  var REFRESH_MS = 60000;
  var rows = document.getElementById('rows');
  var meta = document.getElementById('meta');
  var banner = document.getElementById('banner');
  var failh = document.getElementById('failh');
  var defh = document.getElementById('defh');
  var defs = document.getElementById('defs');
  var fails = document.getElementById('fails');
  var readAt = null;

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) { e.className = cls; }
    if (text !== undefined) { e.textContent = text; }
    return e;
  }

  function clear(node) {
    while (node.firstChild) { node.removeChild(node.firstChild); }
  }

  function utc(iso) {
    return iso.replace('T', ' ').replace('Z', ' UTC');
  }

  function age() {
    if (readAt === null) { return; }
    var s = Math.max(0, Math.round((Date.now() - Date.parse(readAt)) / 1000));
    meta.textContent = 'Read at ' + utc(readAt) + ' (' + s + ' s ago). The page asks again every 60 s; the server reads the network at most every 30 s.';
  }

  function render(d) {
    readAt = d.read_at;
    age();
    clear(rows);
    var unknown = 0;
    d.lines.forEach(function (l) {
      var tr = el('tr', l.unknown || l.defect ? 'unk' : '');
      tr.appendChild(el('th', '', l.name));
      var td = el('td', '');
      if (l.unknown) {
        unknown += 1;
        td.appendChild(el('span', 'badge', 'unknown'));
      }
      if (l.defect) {
        td.appendChild(el('span', 'badge', 'defect'));
      }
      td.appendChild(document.createTextNode(l.value));
      if (l.unknown && l.reasons.length > 0) {
        var ul = el('ul', 'why');
        l.reasons.forEach(function (r) { ul.appendChild(el('li', '', r)); });
        td.appendChild(ul);
      }
      tr.appendChild(td);
      rows.appendChild(tr);
    });
    banner.hidden = d.complete;
    var notes = [];
    if (d.unreadable.length > 0) {
      notes.push('Some figures are unknown: a ? is a figure the source could not give, never a zero.');
    }
    if (d.defects.length > 0) {
      notes.push('Some lines are marked defect: the figure was read and it is wrong.');
    }
    banner.textContent = d.complete ? '' : notes.join(' ');
    clear(fails);
    d.unreadable.forEach(function (f) { fails.appendChild(el('li', '', f.source + ': ' + f.reason)); });
    failh.hidden = d.unreadable.length === 0;
    clear(defs);
    d.defects.forEach(function (f) { defs.appendChild(el('li', '', f.source + ': ' + f.reason)); });
    defh.hidden = d.defects.length === 0;
  }

  function load() {
    fetch('/api/network', { cache: 'no-store' })
      .then(function (r) {
        if (!r.ok) { throw new Error('HTTP ' + r.status); }
        return r.json();
      })
      .then(render)
      .catch(function (e) {
        banner.hidden = false;
        banner.textContent = 'The dashboard server did not answer (' + e.message + '). The figures below, if any, are from the last reading.';
      });
  }

  load();
  setInterval(load, REFRESH_MS);
  setInterval(age, 5000);
}());
</script>
</body>
</html>
`
