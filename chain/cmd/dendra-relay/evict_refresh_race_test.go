package main

// Two races of the relay found when the replay fix of v1.0.4 was reviewed: the file removal of an
// age eviction made after the store lock was released, and the registry refresh that held its
// lock across the read of the chain gateway. Both run the shipped put, refresh and
// deposit paths; the tests only choose the interleaving.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// notBlockedWithin is how long a call that must not wait behind a held read is given to return.
// The calls it bounds take milliseconds; the margin is for a loaded machine under -race.
const notBlockedWithin = 5 * time.Second

// heldReadWindow is how long a call that must wait for a held read runs before the read is let
// through: long enough for it to reach its verdict, which before the wait was a refusal.
const heldReadWindow = 1500 * time.Millisecond

// raceClock is a clock the race tests set while other goroutines read it.
type raceClock struct {
	mu sync.Mutex
	t  float64
}

func (c *raceClock) now() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *raceClock) set(t float64) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

func TestPutEvictionKeepsTheNewerFileOfTheSameKey(t *testing.T) {
	// put evicts the entries past the retention under the store lock. Their files used to be
	// removed once the lock was released, so a deposit of the same key in that gap wrote a new file
	// under the same name, the late removal erased it, and the entry lived on in RAM only, lost at
	// the next restart. The test takes the counters lock, so the evicting deposit is held where it
	// counts its evictions, after it released the store lock and, before the fix, before it removed
	// the files; the deposit of the same key runs while it is held.
	const kind, key = "res", "job1__m1"
	older, newer := []byte(`{"result":"older"}`), []byte(`{"result":"newer"}`)
	r := newTestRelay(t, nil)
	wall := float64(time.Now().Unix())
	clock := &raceClock{t: wall - r.cfg.retention - 1}
	r.now = clock.now
	if err := r.put(kind, key, older); err != nil {
		t.Fatalf("the older deposit: %v", err)
	}
	// The older entry is now past the retention, and the next deposit evicts it. The wall time is
	// kept, so the restart below reloads what a real restart would.
	clock.set(wall)

	r.counters.mu.Lock()
	var once sync.Once
	release := func() { once.Do(r.counters.mu.Unlock) }
	defer release()

	evicting := make(chan error, 1)
	go func() { evicting <- r.put(kind, "job2__m2", []byte(`{"result":"other"}`)) }()
	// Polled with TryLock: a put that counted its evictions under the store lock would hold that
	// lock while it waits for the counters, and a blocking read here would never return.
	evicted := func() bool {
		if !r.store.mu.TryLock() {
			return false
		}
		defer r.store.mu.Unlock()
		_, held := r.store.kinds[kind].get(key)
		return !held
	}
	deadline := time.Now().Add(10 * time.Second)
	for !evicted() {
		if time.Now().After(deadline) {
			t.Fatal("the evicting deposit never evicted the older entry and released the store lock")
		}
		time.Sleep(time.Millisecond)
	}
	if err := r.put(kind, key, newer); err != nil {
		t.Fatalf("the deposit of the evicted key was refused: %v", err)
	}
	select {
	case err := <-evicting:
		// Without the hold the race below was never run, and a pass would prove nothing.
		t.Fatalf("the evicting deposit was not held at its eviction count (err=%v): the race did not run", err)
	default:
	}
	release()
	select {
	case err := <-evicting:
		if err != nil {
			t.Fatalf("the evicting deposit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the evicting deposit did not finish once released")
	}

	if got := r.get(kind, key); string(got) != string(newer) {
		t.Fatalf("RAM holds %q under the key, want the newer deposit %q", got, newer)
	}
	path := filepath.Join(r.cfg.storeDir, kind, storeRecordName(kind, key))
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the file of the newer deposit is gone (%v): its entry lives in RAM only", err)
	}
	restarted := newTestRelay(t, func(c *config) { c.storeDir = r.cfg.storeDir })
	if got := restarted.get(kind, key); string(got) != string(newer) {
		t.Fatalf("after a restart the key holds %q, want the newer deposit %q", got, newer)
	}
}

// heldGateway is a chain gateway whose reads, from a chosen one on, wait until the test lets
// them through. The first reads answer at once, so a copy can be loaded before the slow one.
type heldGateway struct {
	mu          sync.Mutex
	calls       int
	holdFrom    int
	bodies      func(call int) string
	entered     chan struct{}
	enterOnce   sync.Once
	release     chan struct{}
	releaseOnce sync.Once
}

func newHeldGateway(holdFrom int, bodies func(call int) string) *heldGateway {
	return &heldGateway{holdFrom: holdFrom, bodies: bodies, entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *heldGateway) fetch() ([]byte, error) {
	g.mu.Lock()
	g.calls++
	call := g.calls
	g.mu.Unlock()
	if call == g.holdFrom {
		g.enterOnce.Do(func() { close(g.entered) })
		<-g.release
	}
	return []byte(g.bodies(call)), nil
}

// open lets the held read through. Safe to call again, so a test can defer it and still open early.
func (g *heldGateway) open() {
	g.releaseOnce.Do(func() { close(g.release) })
}

// minerDoc is a gateway answer naming one operator per miner.
func minerDoc(pairs ...string) string {
	rows := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		rows = append(rows, fmt.Sprintf(`{"miner_id":%q,"operator":%q}`, pairs[i], pairs[i+1]))
	}
	return `{"miner":[` + strings.Join(rows, ",") + `]}`
}

// signedPubRequest is one signed pub deposit as the relay's handler receives it.
func signedPubRequest(t *testing.T, k testKey, miner string, body []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/pub/"+miner, strings.NewReader(string(body)))
	for name, v := range swHeaders(t, k, "pub", miner, body, miner, 7) {
		req.Header.Set(name, v)
	}
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return req
}

// registryRelay is a relay in enforce mode attributing against the real registry cache.
func registryRelay(t *testing.T, clock *raceClock, reg *registryCache) *relay {
	t.Helper()
	r := newTestRelay(t, func(c *config) {
		c.signMode = "enforce"
		c.registryURL = "http://registry.bench.invalid"
	})
	r.now = clock.now
	r.registry = minerRegistry{reg}
	return r
}

// serve answers one request through the relay's handler.
func serve(r *relay, req *http.Request) (int, string) {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// duringHeldRead sends the first deposit, which reads the gateway and is held there, runs the
// second call while that read is held for at most window, then lets the read through. It answers
// the second call's status and body, and whether it answered while the read was still held. The
// first deposit must end accepted. Requests are signed by the caller: a goroutine may not end the
// test.
func duringHeldRead(t *testing.T, r *relay, gw *heldGateway, window time.Duration, first *http.Request,
	second func() (int, string)) (int, string, bool) {
	t.Helper()
	defer gw.open()
	var firstCode int
	var firstBody string
	firstDone := make(chan struct{})
	go func() {
		firstCode, firstBody = serve(r, first)
		close(firstDone)
	}()
	select {
	case <-gw.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first deposit never read the gateway")
	}
	var code int
	var body string
	secondDone := make(chan struct{})
	go func() {
		code, body = second()
		close(secondDone)
	}()
	early := false
	select {
	case <-secondDone:
		early = true
	case <-time.After(window):
	}
	gw.open()
	for _, done := range []chan struct{}{firstDone, secondDone} {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a call did not finish once the gateway answered")
		}
	}
	if firstCode != http.StatusOK {
		t.Fatalf("the deposit that read the gateway answered %d: %s", firstCode, firstBody)
	}
	return code, body, early
}

func TestSignedDepositDoesNotWaitForRegistryRefresh(t *testing.T) {
	// The registry refresh read the chain gateway while holding the lock every lookup takes, so one
	// slow read held every signed deposit, up to the registry timeout. A deposit the copy in place
	// can already accept (a current copy that names its miner) must be answered while another
	// deposit's re-read, for a miner the copy does not know yet, is still waiting on the gateway.
	k1, k2 := newTestKey(t), newTestKey(t)
	gw := newHeldGateway(2, func(call int) string {
		if call == 1 {
			return minerDoc("m1", k1.address)
		}
		return minerDoc("m1", k1.address, "m2", k2.address)
	})
	defer gw.open()
	clock := &raceClock{t: float64(time.Now().Unix())}
	reg := newRegistryCache(gw.fetch, clock.now, registryExpiry)
	if !reg.refresh() {
		t.Fatal("the first read of the registry failed")
	}
	r := registryRelay(t, clock, reg)
	known := signedPubRequest(t, k1, "m1", []byte(`{"pk":"m1"}`))
	code, body, early := duringHeldRead(t, r, gw, notBlockedWithin, signedPubRequest(t, k2, "m2", []byte(`{"pk":"m2"}`)),
		func() (int, string) { return serve(r, known) })
	if !early {
		t.Fatalf("a deposit the current copy could attribute waited more than %s behind another deposit's gateway read", notBlockedWithin)
	}
	if code != http.StatusOK {
		t.Fatalf("the deposit of a miner the current copy names answered %d: %s", code, body)
	}
	if op, st := (minerRegistry{reg}).operator("m2"); op != k2.address || st != Fees {
		t.Fatalf("after the re-read the copy answers %q %s for the new miner, want its operator and %s", op, st, Fees)
	}
}

func TestRegistryRefreshKeepsTheNewestRead(t *testing.T) {
	// The other half of the refresh fix: with the gateway read outside the lock, two refreshes can
	// overlap. A read that began first and answers last carries the older registry, and swapping it
	// in would bring back an operator the chain has replaced. The later read must stand, and the
	// later refresh must not wait behind the earlier one's gateway read either.
	gw := newHeldGateway(1, func(call int) string {
		if call == 1 {
			return minerDoc("m1", "op-old")
		}
		return minerDoc("m1", "op-new")
	})
	defer gw.open()
	clock := &raceClock{t: 1000}
	reg := minerRegistry{newRegistryCache(gw.fetch, clock.now, registryExpiry)}

	earlier := make(chan bool, 1)
	go func() { earlier <- reg.refresh() }()
	select {
	case <-gw.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the earlier refresh never read the gateway")
	}
	later := make(chan bool, 1)
	go func() { later <- reg.refresh() }()
	select {
	case ok := <-later:
		if !ok {
			t.Fatal("the later refresh failed")
		}
	case <-time.After(notBlockedWithin):
		t.Fatalf("the later refresh waited more than %s behind the earlier one's gateway read", notBlockedWithin)
	}
	if op, st := reg.operator("m1"); op != "op-new" || st != Fees {
		t.Fatalf("after the later read: %q %s, want op-new %s", op, st, Fees)
	}
	gw.open()
	select {
	case ok := <-earlier:
		if !ok {
			t.Fatal("the earlier refresh reported a failed read")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the earlier refresh did not finish once the gateway answered")
	}
	if op, st := reg.operator("m1"); op != "op-new" || st != Fees {
		t.Fatalf("the earlier read overwrote the later one: %q %s, want op-new %s", op, st, Fees)
	}
}

// The four cases below are the answers the copy in place would get wrong while a read is in
// flight. Each caller must wait for that read and decide on what it brings, as it did when the
// lookup waited on the lock.

func TestRegistryChallengeWaitsForTheReadInFlight(t *testing.T) {
	// A stale copy under refresh: an admission challenge needs a current registration, which the
	// copy in place cannot give. Deciding on it would refuse a registered miner (403).
	k1, k2 := newTestKey(t), newTestKey(t)
	doc := minerDoc("m1", k1.address, "m2", k2.address)
	gw := newHeldGateway(2, func(int) string { return doc })
	defer gw.open()
	wall := float64(time.Now().Unix())
	clock := &raceClock{t: wall - registryExpiry - 10}
	reg := newRegistryCache(gw.fetch, clock.now, registryExpiry)
	if !reg.refresh() {
		t.Fatal("the first read of the registry failed")
	}
	clock.set(wall)
	r := registryRelay(t, clock, reg)
	code, body, _ := duringHeldRead(t, r, gw, heldReadWindow, signedPubRequest(t, k2, "m2", []byte(`{"pk":"m2"}`)),
		func() (int, string) {
			rec := httptest.NewRecorder()
			r.binaryChallenge(rec, "m1")
			return rec.Code, rec.Body.String()
		})
	if code != http.StatusOK {
		t.Fatalf("the challenge of a registered miner during a refresh answered %d: %s", code, body)
	}
}

func TestRegistryFirstFillWaitsForTheReadInFlight(t *testing.T) {
	// At boot the copy was never read. A deposit arriving during the first read would be refused
	// as REGISTRY_MUTE by a copy that holds nothing yet.
	k1, k2 := newTestKey(t), newTestKey(t)
	doc := minerDoc("m1", k1.address, "m2", k2.address)
	gw := newHeldGateway(1, func(int) string { return doc })
	defer gw.open()
	clock := &raceClock{t: float64(time.Now().Unix())}
	reg := newRegistryCache(gw.fetch, clock.now, registryExpiry)
	r := registryRelay(t, clock, reg)
	second := signedPubRequest(t, k2, "m2", []byte(`{"pk":"m2"}`))
	code, body, _ := duringHeldRead(t, r, gw, heldReadWindow, signedPubRequest(t, k1, "m1", []byte(`{"pk":"m1"}`)),
		func() (int, string) { return serve(r, second) })
	if code != http.StatusOK {
		t.Fatalf("a deposit during the first read of the registry answered %d: %s", code, body)
	}
}

func TestRegistryUnknownMinerWaitsForTheReadInFlight(t *testing.T) {
	// A current copy, two miners registered since it was read: the first one's deposit re-reads
	// the registry; the second one's, under the re-read floor, would be refused as UNKNOWN_MINER by
	// the copy that does not name it yet.
	k1, k2, k3 := newTestKey(t), newTestKey(t), newTestKey(t)
	gw := newHeldGateway(2, func(call int) string {
		if call == 1 {
			return minerDoc("m1", k1.address)
		}
		return minerDoc("m1", k1.address, "m2", k2.address, "m3", k3.address)
	})
	defer gw.open()
	clock := &raceClock{t: float64(time.Now().Unix())}
	reg := newRegistryCache(gw.fetch, clock.now, registryExpiry)
	if !reg.refresh() {
		t.Fatal("the first read of the registry failed")
	}
	r := registryRelay(t, clock, reg)
	second := signedPubRequest(t, k3, "m3", []byte(`{"pk":"m3"}`))
	code, body, _ := duringHeldRead(t, r, gw, heldReadWindow, signedPubRequest(t, k2, "m2", []byte(`{"pk":"m2"}`)),
		func() (int, string) { return serve(r, second) })
	if code != http.StatusOK {
		t.Fatalf("a newly registered miner's deposit during another's re-read answered %d: %s", code, body)
	}
}

func TestRegistryReplacedOperatorWaitsOnAStaleCopy(t *testing.T) {
	// A stale copy names the operator the chain has since replaced. A deposit signed by the old
	// key during the refresh would be accepted by the copy in place; it must wait and be refused
	// by the read that names the new operator.
	kOld, kNew, k2 := newTestKey(t), newTestKey(t), newTestKey(t)
	gw := newHeldGateway(2, func(call int) string {
		if call == 1 {
			return minerDoc("m1", kOld.address, "m2", k2.address)
		}
		return minerDoc("m1", kNew.address, "m2", k2.address)
	})
	defer gw.open()
	wall := float64(time.Now().Unix())
	clock := &raceClock{t: wall - registryExpiry - 10}
	reg := newRegistryCache(gw.fetch, clock.now, registryExpiry)
	if !reg.refresh() {
		t.Fatal("the first read of the registry failed")
	}
	clock.set(wall)
	r := registryRelay(t, clock, reg)
	replaced := signedPubRequest(t, kOld, "m1", []byte(`{"pk":"m1"}`))
	code, body, _ := duringHeldRead(t, r, gw, heldReadWindow, signedPubRequest(t, k2, "m2", []byte(`{"pk":"m2"}`)),
		func() (int, string) { return serve(r, replaced) })
	if code != http.StatusUnauthorized || !strings.Contains(body, reasonForeignKey) {
		t.Fatalf("a deposit signed by the replaced operator during the refresh answered %d: %s, want 401 %s",
			code, body, reasonForeignKey)
	}
}

func TestRegistryJobLookupWaitsForTheFirstFill(t *testing.T) {
	// The job registry shares the machinery: a payer lookup during the first read of the job list
	// would answer nobody, NEVER_READ, from a copy that holds nothing yet.
	gw := newHeldGateway(1, func(int) string { return `{"jobs":[{"id":"j1","client":"payer"}]}` })
	defer gw.open()
	clock := &raceClock{t: 1000}
	jobs := newJobRegistry(gw.fetch, clock.now, registryExpiry, nil)
	go jobs.refresh()
	select {
	case <-gw.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first read of the job list never reached the gateway")
	}
	type answer struct {
		client string
		state  RegState
	}
	got := make(chan answer, 1)
	go func() {
		c, st := jobs.client("j1")
		got <- answer{c, st}
	}()
	var a answer
	select {
	case a = <-got:
	case <-time.After(heldReadWindow):
		gw.open()
		select {
		case a = <-got:
		case <-time.After(10 * time.Second):
			t.Fatal("the job lookup did not finish once the gateway answered")
		}
	}
	if a.client != "payer" || a.state != Fees {
		t.Fatalf("a job lookup during the first read answered %q %s, want payer %s", a.client, a.state, Fees)
	}
}
