package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type object = map[string]any

type config struct {
	host, rest, rpc, eventRPC, socket, genesis, cors string
	port, timing                                     int
	stale                                            int64
	refresh, chainRefresh, ttl                       float64
	mainnet                                          bool
	chainID                                          string
}

func settings(lookup func(string) (string, bool)) (config, error) {
	get := func(key, fallback string) string {
		if v, ok := lookup("DENDRA_" + key); ok {
			return v
		}
		return fallback
	}
	c := config{host: get("PROOF_HOST", "127.0.0.1"), cors: get("PROOF_CORS", ""), mainnet: get("PROOF_MAINNET", "") == "1",
		socket: get("PROOF_EVENT_SOCKET", ""), genesis: get("SUPPLY_GENESIS", "")}
	c.chainID = get("CHAIN_ID", "")
	if get("PROOF_PUBLIC_ORIGIN", "") == "1" {
		return c, errors.New("DENDRA_PROOF_PUBLIC_ORIGIN=1 is not supported by this reader. Unset it")
	}
	if mode := strings.ToLower(strings.TrimSpace(get("CHAIN_READ", ""))); mode != "" && mode != "rest" {
		return c, fmt.Errorf("DENDRA_CHAIN_READ=%q is unavailable in the proof image. Set it to rest", mode)
	}
	for _, item := range []struct {
		key, def string
		lo, hi   float64
		dst      *float64
	}{
		{"PROOF_REFRESH_S", "15", 1, 86400, &c.refresh}, {"PROOF_CHAIN_REFRESH_S", "30", 5, 300, &c.chainRefresh}, {"SUPPLY_TTL_S", "15", 5, 3600, &c.ttl},
	} {
		raw := get(item.key, item.def)
		n, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(n) || n < item.lo || n > item.hi {
			return c, fmt.Errorf("DENDRA_%s=%q is invalid. Set it to %g through %g seconds", item.key, raw, item.lo, item.hi)
		}
		*item.dst = n
	}
	raw := get("PROOF_STALE_S", "300")
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v < 60 || v > 86400 {
		return c, fmt.Errorf("DENDRA_PROOF_STALE_S=%q is invalid. Set it to 60 through 86400 whole seconds", raw)
	}
	c.stale = v
	if 2*c.chainRefresh > float64(v) {
		return c, fmt.Errorf("DENDRA_PROOF_CHAIN_REFRESH_S=%g exceeds half of DENDRA_PROOF_STALE_S=%d. Reduce it to at most %g", c.chainRefresh, v, float64(v)/2)
	}
	raw = get("PROOF_PORT", "8090")
	c.port, err = strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || c.port < 0 || c.port > 65535 {
		return c, fmt.Errorf("DENDRA_PROOF_PORT=%q is invalid. Choose a port from 0 to 65535", raw)
	}
	raw = get("PROOF_TIMING_BUDGET", "12")
	c.timing, err = strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return c, fmt.Errorf("DENDRA_PROOF_TIMING_BUDGET=%q is invalid. Enter a whole number of jobs", raw)
	}
	node := strings.TrimSpace(get("NODE", ""))
	if node == "" {
		node = "127.0.0.1"
	}
	if !strings.Contains(node, "://") {
		node = "tcp://" + node
	}
	u, err := url.Parse(node)
	if err != nil || u.Hostname() == "" {
		return c, errors.New("DENDRA_NODE has no usable host. Enter a node URL such as tcp://node:26657")
	}
	scheme := "http://"
	if u.Scheme == "https" {
		scheme = "https://"
	}
	base := func(key, fallback string) string {
		return strings.TrimRight(first(strings.TrimSpace(get(key, "")), fallback), "/")
	}
	c.rest = base("REST_URL", scheme+net.JoinHostPort(u.Hostname(), "1317"))
	rpc := scheme + net.JoinHostPort(u.Hostname(), first(u.Port(), "26657"))
	c.rpc = base("RPC_URL", rpc)
	c.eventRPC = base("PROOF_RPC", rpc)
	return c, nil
}

func first(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type service struct {
	config
	reader              *reader
	now                 func() time.Time
	elapsed             func(time.Time) float64
	wait                func(context.Context, time.Duration) bool
	mu                  sync.RWMutex
	doc, light, payload object
	rows                []object // the list of ?part=miners, of the same reading as doc
	failing             any
	balances            balanceCache
	// Only the heavy reader touches these caches.
	history     history
	auditWindow window
	origins     originCache
	params      object
	paramsAt    time.Time
}

func newService(c config) *service {
	return &service{config: c, reader: newReader(c), now: time.Now, elapsed: func(start time.Time) float64 { return time.Since(start).Seconds() }, wait: pause,
		payload: object{"refresh": object{"current": false, "attempted_at": nil, "failing_since": nil, "reason": "first refresh not completed", "snapshot_generated_at": nil, "build_s": nil, "gap_s": nil, "slow_build": nil}}}
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (s *service) runReaders(ctx context.Context) {
	var wg sync.WaitGroup
	loop := func(step func(context.Context) float64) {
		for ctx.Err() == nil {
			gap := step(ctx)
			if ctx.Err() != nil || !s.wait(ctx, time.Duration(gap*float64(time.Second))) {
				return
			}
		}
	}
	wg.Go(func() { loop(s.refreshProof) })
	wg.Go(func() { loop(s.readChain) })
	wg.Wait()
}

func chainBlock(h int64, epoch any, at, stale int64) object {
	block := object{"height": positive(h), "last_block_epoch": epoch, "last_block_age_s": nil, "stale": nil, "stale_threshold_s": stale, "read_at": at}
	if t, ok := epoch.(int64); ok && at-t > -stale {
		block["last_block_age_s"] = at - t
		block["stale"] = at-t >= stale
	}
	return block
}

func (c config) pinsMainnet() bool {
	return c.mainnet || c.chainID == "dendra"
}

func (c config) acceptsChain(network string) bool {
	if network == "" || c.chainID != "" && network != c.chainID {
		return false
	}
	return !c.mainnet || network == "dendra"
}

func (s *service) readChain(ctx context.Context) float64 {
	h, epoch, network, ok := s.reader.head(ctx, 20)
	if !ok || h <= 0 || !s.acceptsChain(network) {
		return s.chainRefresh
	}
	light := chainBlock(h, epoch, s.now().Unix(), s.stale)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.light = light
	if s.doc != nil && light["read_at"].(int64) > readAt(s.doc) {
		s.doc = maps.Clone(s.doc)
		s.doc["chain"] = light
		s.payload = maps.Clone(s.payload)
		s.payload["chain"] = light
	}
	return s.chainRefresh
}

func readAt(doc object) int64 { return doc["chain"].(object)["read_at"].(int64) }

func withdraw(doc object, why string) object {
	out := maps.Clone(doc)
	chain := maps.Clone(doc["chain"].(object))
	chain["last_block_age_s"] = nil
	chain["stale"] = nil
	if chain["verdict_withdrawn"] == nil {
		chain["verdict_withdrawn"] = why
	}
	out["chain"] = chain
	return out
}

func (s *service) snapshot() object {
	s.mu.RLock()
	doc := s.payload
	s.mu.RUnlock()
	if doc["chain"] != nil {
		age := s.now().Unix() - readAt(doc)
		if age >= s.stale {
			return withdraw(doc, "the chain reading is older than stale_threshold_s")
		}
		if age <= -s.stale {
			return withdraw(doc, "the clock of the feed is behind the chain reading by stale_threshold_s or more")
		}
	}
	return doc
}

// miners answers ?part=miners: one row per miner, with the counts and the dates of the reading they belong to.
func (s *service) miners() object {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := object{"rows": s.rows}
	for _, k := range []string{"generated_at", "height", "refresh", "miners", "credits"} {
		if v, known := s.payload[k]; known {
			out[k] = v
		}
	}
	return out
}

func tenth(n float64) float64 {
	v, _ := strconv.ParseFloat(strconv.FormatFloat(n, 'f', 1, 64), 64)
	return v
}

func (s *service) refreshProof(ctx context.Context) float64 {
	start := s.now()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	doc, why := s.build(withBudget(ctx, 32000))
	elapsed := s.elapsed(start)
	floor := s.refresh
	if why != "" {
		floor = min(floor, 30)
	}
	gap := max(floor, tenth(4*elapsed))
	s.mu.Lock()
	defer s.mu.Unlock()
	var reason, generated any
	if why == "" {
		if s.light != nil && s.light["read_at"].(int64) > readAt(doc) {
			doc["chain"] = s.light
		}
		s.rows, _ = doc[rowsKey].([]object)
		delete(doc, rowsKey)
		s.doc = doc
		s.failing = nil
	} else {
		reason = why
		if s.failing == nil {
			s.failing = start.Unix()
		}
		doc = object{}
		if s.doc != nil {
			doc = withdraw(s.doc, "the last refresh failed")
			if s.light != nil && s.light["read_at"].(int64) >= readAt(s.doc) {
				doc["chain"] = s.light
			}
		}
	}
	generated = doc["generated_at"]
	s.payload = maps.Clone(doc)
	s.payload["refresh"] = object{"current": why == "", "attempted_at": start.Unix(), "failing_since": s.failing, "reason": reason,
		"snapshot_generated_at": generated, "gap_s": gap, "build_s": tenth(elapsed), "slow_build": elapsed > s.refresh}
	return gap
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		http.Error(w, "Unsupported method", http.StatusNotImplemented)
		return
	}
	var doc object
	status := 200
	path, _, _ := strings.Cut(r.RequestURI, "?")
	switch {
	case path == "/proof" || path == "/":
		if r.URL.Query().Get("part") == "miners" {
			doc = s.miners()
		} else {
			doc = s.snapshot()
		}
	case path == "/supply" || path == "/pockets":
		doc, status = s.balanceAnswer(r.Context(), path)
	case r.RequestURI == "/health":
		doc = object{"status": "ok"}
	default:
		doc = object{"error": "not found"}
		status = 404
	}
	origins := strings.FieldsFunc(s.cors, func(c rune) bool { return c == ',' })
	var allowed []string
	for _, o := range origins {
		if o = strings.TrimSpace(o); o != "" {
			allowed = append(allowed, o)
		}
	}
	hdr := w.Header()
	if slices.Contains(allowed, "*") {
		hdr.Set("Access-Control-Allow-Origin", "*")
	} else if len(allowed) > 0 {
		hdr.Set("Vary", "Origin")
		if o := r.Header.Get("Origin"); slices.Contains(allowed, o) {
			hdr.Set("Access-Control-Allow-Origin", o)
		}
	}
	body, err := json.Marshal(doc)
	if err != nil {
		http.Error(w, "The reading cannot be encoded. Retry after the next refresh.", http.StatusServiceUnavailable)
		return
	}
	hdr.Set("Content-Type", "application/json")
	hdr.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// Bound connections before net/http allocates a goroutine and a header buffer.
type limitedListener struct {
	net.Listener
	slots chan struct{}
}
type limitedConn struct {
	net.Conn
	release func()
}

func (c *limitedConn) Close() error { defer c.release(); return c.Conn.Close() }
func (l limitedListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.slots <- struct{}{}:
			return &limitedConn{c, sync.OnceFunc(func() { <-l.slots })}, nil
		default:
			c.Close()
		}
	}
}

func run(ctx context.Context, c config) error {
	ln, err := net.Listen("tcp", net.JoinHostPort(c.host, strconv.Itoa(c.port)))
	if err != nil {
		return err
	}
	s := newService(c)
	timeout := 30 * time.Second
	if c.mainnet {
		timeout = 5 * time.Second
	}
	server := http.Server{Handler: s, ReadTimeout: timeout, WriteTimeout: timeout + 14*time.Second, IdleTimeout: timeout, MaxHeaderBytes: 64 << 10, BaseContext: func(net.Listener) context.Context { return ctx }}
	server.SetKeepAlivesEnabled(false)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() { s.runReaders(ctx) })
	wg.Go(func() {
		<-ctx.Done()
		stop, done := context.WithTimeout(context.Background(), 4*time.Second)
		defer done()
		if server.Shutdown(stop) != nil {
			server.Close()
		}
	})
	err = server.Serve(limitedListener{ln, make(chan struct{}, 8)})
	cancel()
	wg.Wait()
	s.reader.client.CloseIdleConnections()
	s.reader.events.CloseIdleConnections()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func probe(client *http.Client, target string) bool {
	resp, err := client.Get(target)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == 200
}

func selfTest() error {
	jobs := []job{{id: "one", texts: &texts{state: "open+paid+disputed+resolved+quorum", miner: "a"},
		jury: &jury{voters: 3, largest: 2, distinct: 2, slashes: []slash{{"b", 7}}}}}
	doc, _, _ := summarize(jobs, &deferred{opened: 1}, &unwinds{}, "", 9)
	if obj(doc["audit_outcomes"])["verified"] != 1 || obj(doc["jobs"])["settled"] != 1 || obj(doc["slashes"])["events"] != 1 || doc["origin"] != nil || doc["external_demand"] != nil {
		return errors.New("the sample reading differs from one verified audit, one settlement and one slash. Check the proof build")
	}
	s := newService(config{stale: 60})
	doc["chain"] = chainBlock(9, int64(9), 10, 60)
	s.payload = doc
	s.now = func() time.Time { return time.Unix(70, 0) }
	if obj(s.snapshot()["chain"])["stale"] != nil || obj(doc["chain"])["stale"] != false {
		return errors.New("the expired reading kept a verdict or changed the original. Check the proof build")
	}
	return nil
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--selftest" {
		if err := selfTest(); err != nil {
			log.Fatal(err)
		}
		fmt.Println("dendra-proof self-test passed")
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("dendra-proof", version)
		return
	}
	if len(os.Args) == 2 && strings.HasPrefix(os.Args[1], "--healthcheck=") {
		client := http.Client{Timeout: 3 * time.Second, CheckRedirect: noRedirect}
		if !probe(&client, strings.TrimPrefix(os.Args[1], "--healthcheck=")) {
			os.Exit(1)
		}
		return
	}
	c, err := settings(os.LookupEnv)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c); err != nil {
		log.Fatal(err)
	}
}

var version = "dev"
