package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// fakeChain is the chain of the benches: accounts, a balance, a height that moves one block per status read, and a
// send whose outcome each bench chooses.
type fakeChain struct {
	mu        sync.Mutex
	key       string
	keyErr    error
	chainID   string
	height    uint64
	catching  bool
	statusErr error
	accounts  map[string]bool
	existsErr error
	// existsErrFor fails the reads of one address only; appearOnStatus is an account a block includes at the next
	// status read, between two reads of the service.
	existsErrFor   string
	appearOnStatus string
	bal            int64
	balErr         error
	fee            int64

	sends     []string
	timeouts  []uint64
	sendDelay time.Duration
	// outcome of a send: accepted and included (the default), accepted and never included, refused, unknown.
	outcome   string
	inFlight  int
	maxFlight int
}

func newFake() *fakeChain {
	return &fakeChain{key: testAddr(9999), chainID: "dendra-mainnet-1", height: 100, accounts: map[string]bool{},
		bal: 10_000_000, fee: 250, outcome: "included"}
}

func (f *fakeChain) keyAddress(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.key, f.keyErr
}

func (f *fakeChain) status(context.Context) (nodeStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return nodeStatus{}, f.statusErr
	}
	f.height++
	if f.appearOnStatus != "" {
		f.accounts[f.appearOnStatus] = true
	}
	return nodeStatus{chainID: f.chainID, height: f.height, catchingUp: f.catching}, nil
}

func (f *fakeChain) accountExists(_ context.Context, a string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a == f.existsErrFor {
		return false, errors.New("this account cannot be read")
	}
	return f.accounts[a], f.existsErr
}

func (f *fakeChain) balance(context.Context, string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bal, f.balErr
}

func (f *fakeChain) send(_ context.Context, a string, timeout uint64) sendResult {
	f.mu.Lock()
	f.inFlight++
	if f.inFlight > f.maxFlight {
		f.maxFlight = f.inFlight
	}
	delay := f.sendDelay
	f.mu.Unlock()
	time.Sleep(delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight--
	f.sends = append(f.sends, a)
	f.timeouts = append(f.timeouts, timeout)
	hash := fmt.Sprintf("%064X", len(f.sends))
	switch f.outcome {
	case "refused":
		return sendResult{class: sendRefused, txhash: hash, detail: "code 13: insufficient fee"}
	case "unknown":
		return sendResult{class: sendUnknown, detail: "context deadline exceeded"}
	case "unknown-included":
		f.accounts[a] = true
		f.bal -= openAmountUdndr + f.fee
		return sendResult{class: sendUnknown, detail: "context deadline exceeded"}
	case "lost":
		return sendResult{class: sendAccepted, txhash: hash}
	}
	f.accounts[a] = true
	f.bal -= openAmountUdndr + f.fee
	return sendResult{class: sendAccepted, txhash: hash}
}

func (f *fakeChain) sendCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sends)
}

func testAddr(i int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("bench-address-%d", i)))
	s, err := bech32.ConvertAndEncode(addressPrefix, sum[:addressBytes])
	if err != nil {
		panic(err)
	}
	return s
}

func testConfig(dir string) config {
	return config{listen: "127.0.0.1:0", keyName: "accounts", keyringDir: "/run/keyring", node: "tcp://node:26757",
		chainID: "dendra-mainnet-1", gasPrice: big.NewRat(25, 10000), feeUdndr: 250, minBalance: dayCost(250),
		dataDir: dir, maxBody: maxBodyBytes}
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// bench builds a service on a fresh data folder without boot's lock, so a bench can start a second service on the
// same folder the way a restart does.
func bench(t *testing.T, f *fakeChain, dir string, clk *clock) *service {
	t.Helper()
	l, err := openLedger(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := newService(testConfig(dir), f, l, clk.now, t.Logf)
	s.keyAddr = f.key
	s.sleep = func(context.Context, time.Duration) error { clk.add(pollEvery); return nil }
	return s
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)} }

func post(s http.Handler, body, peer string, xff ...string) (int, map[string]any) {
	r := httptest.NewRequest(http.MethodPost, openPath, strings.NewReader(body))
	if peer != "" {
		r.RemoteAddr = peer
	}
	for _, x := range xff {
		r.Header.Add("X-Forwarded-For", x)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var doc map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &doc)
	return w.Code, doc
}

func openBody(a string) string { return fmt.Sprintf(`{"address":%q}`, a) }

func peerN(i int) string { return fmt.Sprintf("198.51.100.%d:40000", i%250+1) }

func TestOpenSendsOneUdndrAndAnswersTheContract(t *testing.T) {
	f := newFake()
	s := bench(t, f, t.TempDir(), newClock())
	code, doc := post(s, openBody(testAddr(1)), peerN(1))
	if code != 200 || doc["amount_udndr"] != float64(1) || doc["txhash"] == "" || doc["txhash"] == nil {
		t.Fatalf("got %d %v, want 200 with a txhash and amount_udndr 1", code, doc)
	}
	if len(doc) != 2 {
		t.Fatalf("the answer carries %v, the contract names txhash and amount_udndr only", doc)
	}
	if f.sendCount() != 1 || f.sends[0] != testAddr(1) {
		t.Fatalf("sends %v", f.sends)
	}
	if e := s.ledger.find(testAddr(1)); e == nil || e.State != stateSent {
		t.Fatalf("ledger entry %+v, want sent", e)
	}
	// The contract writes txhash first: the raw answer keeps that order.
	r := httptest.NewRequest(http.MethodPost, openPath, strings.NewReader(openBody(testAddr(9))))
	r.RemoteAddr = peerN(9)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if raw := w.Body.String(); !strings.HasPrefix(raw, `{"txhash":"`) || !strings.HasSuffix(strings.TrimSpace(raw), `,"amount_udndr":1}`) {
		t.Fatalf("the answer %q is not in the contract's order", raw)
	}
}

func TestBadAddressIsRefusedBeforeAnyRead(t *testing.T) {
	good := testAddr(2)
	sum := sha256.Sum256([]byte("x"))
	cosmos, _ := bech32.ConvertAndEncode("cosmos", sum[:20])
	long, _ := bech32.ConvertAndEncode(addressPrefix, sum[:32])
	flip := "q"
	if strings.HasSuffix(good, "q") {
		flip = "p"
	}
	bad := []string{
		`{"address":"` + good[:len(good)-1] + flip + `"}`, // checksum
		`{"address":"` + strings.ToUpper(good) + `"}`,     // a second spelling of the same account
		`{"address":"` + cosmos + `"}`,                    // another chain's prefix
		`{"address":"` + long + `"}`,                      // 32 bytes: a module or derived account
		`{"address":""}`,
		`{"address":42}`,
		`{}`,
		`{"address":"` + good + `","amount_udndr":1000000}`, // a second field is refused, never read
		`{"address":"` + good + `"}{"address":"` + good + `"}`,
		`[{"address":"` + good + `"}]`,
		`not json`,
		`{"address":"` + good + `","pad":"` + strings.Repeat("a", 2000) + `"}`,
	}
	for _, b := range bad {
		f := newFake()
		s := bench(t, f, t.TempDir(), newClock())
		code, doc := post(s, b, peerN(1))
		if code != 400 || doc["error"] != errBadAddress {
			t.Errorf("body %.60q: got %d %v, want 400 bad_address", b, code, doc)
		}
		if f.sendCount() != 0 {
			t.Errorf("body %.60q: %d sends", b, f.sendCount())
		}
	}
}

func TestExistingAccountIsNeverSentTo(t *testing.T) {
	f := newFake()
	f.accounts[testAddr(3)] = true
	s := bench(t, f, t.TempDir(), newClock())
	code, doc := post(s, openBody(testAddr(3)), peerN(1))
	if code != 409 || doc["error"] != errAlreadyExists || f.sendCount() != 0 {
		t.Fatalf("got %d %v and %d sends, want 409 already_exists and none", code, doc, f.sendCount())
	}
	if s.ledger.countDay(s.today()) != 0 {
		t.Fatalf("an existing account took a place of the day")
	}
}

func TestAnAddressIsOpenedOnceForEver(t *testing.T) {
	f := newFake()
	clk := newClock()
	s := bench(t, f, t.TempDir(), clk)
	if code, _ := post(s, openBody(testAddr(4)), peerN(1)); code != 200 {
		t.Fatalf("first opening %d", code)
	}
	// Even if the account were gone from the chain's answer, and on a later day, the ledger says once.
	delete(f.accounts, testAddr(4))
	clk.add(48 * time.Hour)
	code, doc := post(s, openBody(testAddr(4)), peerN(2))
	if code != 409 || doc["error"] != errAlreadyExists || f.sendCount() != 1 {
		t.Fatalf("second opening: %d %v, %d sends; want 409 and one send", code, doc, f.sendCount())
	}
}

func TestFiftyFirstOpeningOfTheDayIsRefused(t *testing.T) {
	f := newFake()
	clk := newClock()
	s := bench(t, f, t.TempDir(), clk)
	for i := 0; i < dailyCap; i++ {
		if code, doc := post(s, openBody(testAddr(100+i)), peerN(i)); code != 200 {
			t.Fatalf("opening %d: %d %v", i+1, code, doc)
		}
	}
	code, doc := post(s, openBody(testAddr(500)), peerN(251))
	if code != 429 || doc["error"] != errDailyCap || f.sendCount() != dailyCap {
		t.Fatalf("opening 51: %d %v, %d sends; want 429 daily_cap and %d sends", code, doc, f.sendCount(), dailyCap)
	}
	// The next UTC day opens again.
	clk.add(12 * time.Hour)
	if code, doc := post(s, openBody(testAddr(500)), peerN(251)); code != 200 {
		t.Fatalf("the next day: %d %v", code, doc)
	}
}

// A server of eight cards opens its eight miners in one day, and the ninth opening waits for the next.
func TestOneSourceTakesEightPlacesADay(t *testing.T) {
	if perSourceCap != 8 {
		t.Fatalf("perSourceCap is %d, want 8", perSourceCap)
	}
	f := newFake()
	trusted := "192.0.2.254:5555"
	s := bench(t, f, t.TempDir(), newClock())
	s.cfg.trustedProxy = []byte{192, 0, 2, 254}
	for i := 0; i < perSourceCap; i++ {
		if code, doc := post(s, openBody(testAddr(600+i)), trusted, "203.0.113.7"); code != 200 {
			t.Fatalf("opening %d: %d %v", i, code, doc)
		}
	}
	// The client writes its own X-Forwarded-For first; the front appends the real address last.
	code, doc := post(s, openBody(testAddr(610)), trusted, "192.0.2.99, 203.0.113.7")
	if code != 429 || doc["error"] != errDailyCap {
		t.Fatalf("ninth from one source: %d %v, want 429 daily_cap", code, doc)
	}
	if code, _ := post(s, openBody(testAddr(611)), trusted, "203.0.113.8"); code != 200 {
		t.Fatalf("another source: %d", code)
	}
}

// The per-source cap through the front: an IPv6 client is its /64, an IPv4 client its address, an IPv4-mapped
// address the IPv4 address it maps, and a peer that is not the front is its own address whatever header it writes.
func TestTheSourceIsTheSlash64OrTheIPv4Address(t *testing.T) {
	f := newFake()
	front := "192.0.2.254:5555"
	s := bench(t, f, t.TempDir(), newClock())
	s.cfg.trustedProxy = []byte{192, 0, 2, 254}
	n := 900
	open := func(peer string, xff ...string) int {
		n++
		code, _ := post(s, openBody(testAddr(n)), peer, xff...)
		return code
	}
	// Each of the three sources below spends all its places but two first.
	for i := 0; i < perSourceCap-2; i++ {
		for _, c := range [][2]string{{front, "2001:db8:1:2::b"}, {front, "203.0.113.7"}, {"192.0.2.50:1", "203.0.113.19"}} {
			if got := open(c[0], c[1]); got != 200 {
				t.Fatalf("opening %d of %v: %d", i, c, got)
			}
		}
	}
	for _, c := range []struct {
		name string
		peer string
		xff  string
		want int
	}{
		{"an address of a /64, one place left after it", front, "2001:db8:1:2::a", 200},
		{"the last place of the same /64", front, "2001:db8:1:2:ffff:ffff:ffff:ffff", 200},
		{"one more address of the same /64", front, "2001:db8:1:2:1234::1", 429},
		{"another /64 of the same /48", front, "2001:db8:1:3::a", 200},
		{"an IPv4 address, one place left after it", front, "203.0.113.7", 200},
		{"the same IPv4 address mapped in IPv6", front, "::ffff:203.0.113.7", 200},
		{"the IPv4 address once more", front, "203.0.113.7", 429},
		{"its neighbour in the same /24", front, "203.0.113.8", 200},
		{"a peer that is not the front, one place left after it", "192.0.2.50:1", "203.0.113.20", 200},
		{"the same peer, another header", "192.0.2.50:1", "203.0.113.21", 200},
		{"the same peer once more", "192.0.2.50:1", "203.0.113.22", 429},
	} {
		if got := open(c.peer, c.xff); got != c.want {
			t.Errorf("%s (%s, %s): %d, want %d", c.name, c.peer, c.xff, got, c.want)
		}
	}
	if want := 8 + 3*(perSourceCap-2); f.sendCount() != want {
		t.Fatalf("%d sends, want %d", f.sendCount(), want)
	}
}

func TestConcurrentRequestsForOneAddressSendOnce(t *testing.T) {
	f := newFake()
	f.sendDelay = 30 * time.Millisecond
	s := bench(t, f, t.TempDir(), newClock())
	var wg sync.WaitGroup
	codes := make([]int, 12)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = post(s, openBody(testAddr(700)), peerN(i))
		}(i)
	}
	wg.Wait()
	ok, exists := 0, 0
	for _, c := range codes {
		switch c {
		case 200:
			ok++
		case 409:
			exists++
		}
	}
	if f.sendCount() != 1 || ok != 1 || exists != len(codes)-1 {
		t.Fatalf("sends %d, 200 x%d, 409 x%d (codes %v); want one send, one 200, the rest 409", f.sendCount(), ok, exists, codes)
	}
}

func TestConcurrentSendsNeverOverlap(t *testing.T) {
	f := newFake()
	f.sendDelay = 10 * time.Millisecond
	s := bench(t, f, t.TempDir(), newClock())
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			post(s, openBody(testAddr(800+i)), peerN(i))
		}(i)
	}
	wg.Wait()
	if f.maxFlight != 1 || f.sendCount() != 10 {
		t.Fatalf("%d sends, at most %d at once; want 10, one at a time (one sequence number each)", f.sendCount(), f.maxFlight)
	}
}

func TestRestartInTheMiddleOfTheDayKeepsTheCount(t *testing.T) {
	f := newFake()
	clk := newClock()
	dir := t.TempDir()
	s := bench(t, f, dir, clk)
	for i := 0; i < 30; i++ {
		if code, _ := post(s, openBody(testAddr(900+i)), peerN(i)); code != 200 {
			t.Fatalf("opening %d: %d", i, code)
		}
	}
	// A new process reads the ledger from disk: the same day, 30 already counted.
	s2 := bench(t, f, dir, clk)
	if n := s2.ledger.countDay(s2.today()); n != 30 {
		t.Fatalf("after the restart the day counts %d, want 30", n)
	}
	for i := 30; i < dailyCap; i++ {
		if code, _ := post(s2, openBody(testAddr(900+i)), peerN(i)); code != 200 {
			t.Fatalf("opening %d after the restart: %d", i, code)
		}
	}
	if code, doc := post(s2, openBody(testAddr(990)), peerN(251)); code != 429 || doc["error"] != errDailyCap {
		t.Fatalf("opening 51 after the restart: %d %v", code, doc)
	}
	if code, _ := post(s2, openBody(testAddr(900)), peerN(252)); code != 409 {
		t.Fatalf("an address of before the restart: %d, want 409", code)
	}
}

func TestRefusedSendGivesThePlaceBack(t *testing.T) {
	f := newFake()
	f.outcome = "refused"
	s := bench(t, f, t.TempDir(), newClock())
	code, doc := post(s, openBody(testAddr(1000)), peerN(1))
	if code != 503 || doc["error"] != errUnavailable {
		t.Fatalf("refused send: %d %v, want 503 unavailable", code, doc)
	}
	if s.ledger.find(testAddr(1000)) != nil || s.ledger.countDay(s.today()) != 0 {
		t.Fatalf("a refused send kept its place")
	}
	if s.ledger.doc.Broadcasts[s.today()] != 1 {
		t.Fatalf("a refused send is not counted among the day's broadcasts")
	}
	f.outcome = "included"
	if code, _ := post(s, openBody(testAddr(1000)), peerN(1)); code != 200 {
		t.Fatalf("the retry: %d", code)
	}
}

func TestBroadcastsOfADayAreBounded(t *testing.T) {
	f := newFake()
	f.outcome = "refused"
	s := bench(t, f, t.TempDir(), newClock())
	for i := 0; i < maxBroadcastsPerDay; i++ {
		post(s, openBody(testAddr(1100+i)), peerN(i))
	}
	n := f.sendCount()
	code, doc := post(s, openBody(testAddr(1300)), peerN(1))
	if n != maxBroadcastsPerDay || f.sendCount() != n || code != 503 || doc["error"] != errUnavailable {
		t.Fatalf("%d then %d sends, answer %d %v; want %d, none more, 503", n, f.sendCount(), code, doc, maxBroadcastsPerDay)
	}
}

func TestUnknownSendIsSettledByItsTimeoutHeight(t *testing.T) {
	f := newFake()
	f.outcome = "unknown"
	s := bench(t, f, t.TempDir(), newClock())
	code, doc := post(s, openBody(testAddr(1400)), peerN(1))
	if code != 503 || doc["error"] != errUnavailable || f.sendCount() != 1 {
		t.Fatalf("unknown send: %d %v, %d sends", code, doc, f.sendCount())
	}
	if f.height <= f.timeouts[0] {
		t.Fatalf("released at height %d, before its timeout height %d", f.height, f.timeouts[0])
	}
	if s.ledger.find(testAddr(1400)) != nil {
		t.Fatalf("a send that never reached a block is still held")
	}
	// An unknown answer whose transaction did reach a block opens the account, and is kept as sent.
	f.outcome = "unknown-included"
	post(s, openBody(testAddr(1401)), peerN(2))
	if e := s.ledger.find(testAddr(1401)); e == nil || e.State != stateSent {
		t.Fatalf("an included unknown send is %+v, want sent", e)
	}
}

func TestAPendingSendBlocksEveryOtherSend(t *testing.T) {
	f := newFake()
	f.outcome = "lost"
	clk := newClock()
	s := bench(t, f, t.TempDir(), clk)
	f.existsErr = nil
	// The chain stops answering after the broadcast: the entry cannot be settled.
	s.sleep = func(context.Context, time.Duration) error {
		f.mu.Lock()
		f.statusErr = errors.New("node down")
		f.mu.Unlock()
		clk.add(pollEvery)
		return nil
	}
	if code, _ := post(s, openBody(testAddr(1500)), peerN(1)); code != 503 {
		t.Fatalf("unsettled send: %d, want 503", code)
	}
	// Only the pending address cannot be read: the new address could be sent to, and is not.
	f.mu.Lock()
	f.statusErr = nil
	f.existsErrFor = testAddr(1500)
	f.mu.Unlock()
	if code, _ := post(s, openBody(testAddr(1501)), peerN(2)); code != 503 || f.sendCount() != 1 {
		t.Fatalf("a send behind an unsettled one: %d, %d sends; want 503 and no second send", code, f.sendCount())
	}
	if e := s.ledger.find(testAddr(1500)); e == nil || e.State != statePending {
		t.Fatalf("the unsettled entry is %+v, want pending", e)
	}
	// Once the chain answers and the timeout height is behind, the place is given back and sends resume.
	f.mu.Lock()
	f.existsErrFor = ""
	f.outcome = "included"
	f.height += 2 * timeoutBlocks
	f.mu.Unlock()
	if code, _ := post(s, openBody(testAddr(1501)), peerN(2)); code != 200 {
		t.Fatalf("after the settlement: %d", code)
	}
	if s.ledger.find(testAddr(1500)) != nil {
		t.Fatalf("the dead send is still held")
	}
}

func TestLowBalanceSendsNothing(t *testing.T) {
	f := newFake()
	f.bal = openAmountUdndr + 249
	s := bench(t, f, t.TempDir(), newClock())
	code, doc := post(s, openBody(testAddr(1600)), peerN(1))
	if code != 503 || doc["error"] != errUnavailable || f.sendCount() != 0 || s.ledger.countDay(s.today()) != 0 {
		t.Fatalf("below one send: %d %v, %d sends", code, doc, f.sendCount())
	}
}

func TestNodeNotUsableSendsNothing(t *testing.T) {
	for name, set := range map[string]func(*fakeChain){
		"catching up":   func(f *fakeChain) { f.catching = true },
		"another chain": func(f *fakeChain) { f.chainID = "dendra-testnet-1" },
		"status error":  func(f *fakeChain) { f.statusErr = errors.New("refused") },
		"account error": func(f *fakeChain) { f.existsErr = errors.New("timeout") },
		"balance error": func(f *fakeChain) { f.balErr = errors.New("timeout") },
	} {
		f := newFake()
		set(f)
		s := bench(t, f, t.TempDir(), newClock())
		code, doc := post(s, openBody(testAddr(1700)), peerN(1))
		if code != 503 || doc["error"] != errUnavailable || f.sendCount() != 0 {
			t.Errorf("%s: %d %v, %d sends; want 503 and none", name, code, doc, f.sendCount())
		}
	}
}

func TestOnlyTheOneRoute(t *testing.T) {
	f := newFake()
	s := bench(t, f, t.TempDir(), newClock())
	for _, c := range []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, openPath, 405},
		{http.MethodPut, openPath, 405},
		{http.MethodPost, "/account/v1/open/", 404},
		{http.MethodPost, "/account/v1/send", 404},
		{http.MethodGet, "/", 404},
		{http.MethodGet, "/health", 404},
	} {
		r := httptest.NewRequest(c.method, c.path, strings.NewReader(openBody(testAddr(1800))))
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, w.Code, c.want)
		}
	}
	if f.sendCount() != 0 {
		t.Fatalf("%d sends from other routes", f.sendCount())
	}
}

func TestBucketOf(t *testing.T) {
	trusted := []byte{192, 0, 2, 254}
	for _, c := range []struct {
		peer string
		xff  []string
		want string
	}{
		{"192.0.2.254:1", []string{"203.0.113.7"}, "v4:203.0.113.7"},
		{"192.0.2.254:1", []string{"192.0.2.1, 203.0.113.7"}, "v4:203.0.113.7"},
		{"192.0.2.254:1", []string{"192.0.2.1", "203.0.113.7"}, "v4:203.0.113.7"},
		{"192.0.2.50:1", []string{"203.0.113.7"}, "v4:192.0.2.50"}, // not the proxy: its header is not read
		{"192.0.2.254:1", []string{"2001:db8:1:2:aaaa::1"}, "v6:2001:db8:1:2::"},
		{"192.0.2.254:1", []string{"2001:db8:1:2:bbbb::9"}, "v6:2001:db8:1:2::"},
		{"192.0.2.254:1", []string{"2001:db8:1:3::1"}, "v6:2001:db8:1:3::"},
		{"192.0.2.254:1", []string{"203.0.113.8"}, "v4:203.0.113.8"},
		{"192.0.2.254:1", []string{"::ffff:203.0.113.7"}, "v4:203.0.113.7"},
		{"[::ffff:192.0.2.254]:1", []string{"203.0.113.7"}, "v4:203.0.113.7"}, // the proxy seen as IPv4-mapped
		{"[2001:db8:9:9:1::5]:1", []string{"203.0.113.7"}, "v6:2001:db8:9:9::"},
		{"[::ffff:198.51.100.77]:1", nil, "v4:198.51.100.77"},
		{"192.0.2.254:1", []string{"not-an-address"}, "v4:192.0.2.254"},
		{"192.0.2.254:1", []string{"203.0.113.7, x"}, "v4:192.0.2.254"},
		{"192.0.2.254:1", nil, "v4:192.0.2.254"},
	} {
		r := httptest.NewRequest(http.MethodPost, openPath, nil)
		r.RemoteAddr = c.peer
		for _, x := range c.xff {
			r.Header.Add("X-Forwarded-For", x)
		}
		if got := bucketOf(r, trusted); got != c.want {
			t.Errorf("peer %s xff %v: %s, want %s", c.peer, c.xff, got, c.want)
		}
	}
	r := httptest.NewRequest(http.MethodPost, openPath, nil)
	r.RemoteAddr = "192.0.2.254:1"
	r.Header.Add("X-Forwarded-For", "203.0.113.7")
	if got := bucketOf(r, nil); got != "v4:192.0.2.254" {
		t.Errorf("without a trusted proxy the header is read: %s", got)
	}
}

func TestBootRefusals(t *testing.T) {
	clk := newClock()
	cases := map[string]struct {
		set  func(*fakeChain, *config)
		code int
	}{
		"key absent": {func(f *fakeChain, _ *config) {
			f.keyErr = errors.New(`the service key "accounts" is not in /run/keyring`)
		}, exitKey},
		"balance low":    {func(f *fakeChain, c *config) { f.bal = c.minBalance - 1 }, exitLowBalance},
		"another chain":  {func(f *fakeChain, _ *config) { f.chainID = "dendra-testnet-1" }, exitChain},
		"node down":      {func(f *fakeChain, _ *config) { f.statusErr = errors.New("connection refused") }, exitChain},
		"balance unread": {func(f *fakeChain, _ *config) { f.balErr = errors.New("timeout") }, exitChain},
	}
	for name, c := range cases {
		f := newFake()
		cfg := testConfig(t.TempDir())
		c.set(f, &cfg)
		_, err := boot(cfg, f, clk.now, t.Logf)
		var be *bootError
		if !errors.As(err, &be) || be.code != c.code {
			t.Errorf("%s: %v, want exit %d", name, err, c.code)
		}
	}
	f := newFake()
	cfg := testConfig(t.TempDir())
	if _, err := boot(cfg, f, clk.now, t.Logf); err != nil {
		t.Fatalf("a funded key on the right chain: %v", err)
	}
	// A second service on the same ledger refuses to start.
	_, err := boot(cfg, f, clk.now, t.Logf)
	var be *bootError
	if !errors.As(err, &be) || be.code != exitLedger {
		t.Fatalf("a second service on one ledger: %v, want exit %d", err, exitLedger)
	}
}

func TestASendIncludedAtItsTimeoutHeightIsKept(t *testing.T) {
	f := newFake()
	f.outcome = "lost"
	clk := newClock()
	s := bench(t, f, t.TempDir(), clk)
	s.sleep = func(context.Context, time.Duration) error {
		f.mu.Lock()
		f.statusErr = errors.New("node down")
		f.mu.Unlock()
		clk.add(pollEvery)
		return nil
	}
	a := testAddr(1600)
	if code, _ := post(s, openBody(a), peerN(1)); code != 503 {
		t.Fatalf("unsettled send: %d, want 503", code)
	}
	// Past the timeout height, the first read finds no account and a block includes it before the read again.
	f.mu.Lock()
	f.statusErr = nil
	f.height += 2 * timeoutBlocks
	f.appearOnStatus = a
	f.mu.Unlock()
	if !s.settlePending() {
		t.Fatalf("the entry is still pending")
	}
	if e := s.ledger.find(a); e == nil || e.State != stateSent {
		t.Fatalf("a send included at its timeout height is %+v, want sent: it would be opened twice", e)
	}
}

func TestCorruptLedgerStopsTheStart(t *testing.T) {
	for _, body := range []string{"{not json", `{"version":2,"entries":[]}`, `{"version":1,"entries":"none"}`,
		`{"version":1,"entries":[],"released":{"2026-12-01":{"0123456789abcdef0123456789abcdef":-5}}}`,
		`{"version":1,"entries":[{"address":"dendra1xyz","day":"2026-12-01","state":"sent"}]}`,
		fmt.Sprintf(`{"version":1,"entries":[{"address":%q,"day":"2026-12-01","state":"sent"},{"address":%q,"day":"2026-12-01","state":"sent"}]}`, testAddr(1), testAddr(1)),
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "ledger.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := boot(testConfig(dir), newFake(), newClock().now, t.Logf)
		var be *bootError
		if !errors.As(err, &be) || be.code != exitLedger {
			t.Errorf("ledger %.40q: %v, want exit %d", body, err, exitLedger)
		}
	}
}

func TestLedgerKeepsNoNetworkAddress(t *testing.T) {
	f := newFake()
	clk := newClock()
	dir := t.TempDir()
	s := bench(t, f, dir, clk)
	s.cfg.trustedProxy = []byte{192, 0, 2, 254}
	post(s, openBody(testAddr(1900)), "192.0.2.254:1", "203.0.113.77")
	clk.add(24 * time.Hour)
	post(s, openBody(testAddr(1901)), "192.0.2.254:1", "203.0.113.78")
	raw, err := os.ReadFile(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "203.0.113") {
		t.Fatalf("the ledger holds a client address: %s", raw)
	}
	if e := s.ledger.find(testAddr(1900)); e == nil || e.Source != "" {
		t.Fatalf("yesterday's source digest is kept: %+v", e)
	}
}

func TestTheBodyIsOneKiBAtMost(t *testing.T) {
	body := `{"address":"` + testAddr(7) + `"}`
	pad := func(n int) string { return body + strings.Repeat(" ", n-len(body)) }
	f := newFake()
	s := bench(t, f, t.TempDir(), newClock())
	if code, doc := post(s, pad(maxBodyBytes+1), peerN(1)); code != 400 || doc["error"] != errBadAddress || f.sendCount() != 0 {
		t.Fatalf("a valid body of 1025 bytes: got %d %v, %d sends", code, doc, f.sendCount())
	}
	if code, doc := post(s, pad(maxBodyBytes), peerN(1)); code != 200 {
		t.Fatalf("a valid body of exactly 1024 bytes: got %d %v", code, doc)
	}
}

// The kit reads already_exists as "this key can sign its registration now" and daily_cap as "try tomorrow": an
// address whose account exists is answered already_exists on a full day too, after one read of the chain.
func TestAnExistingAccountOnAFullDayIsAlreadyExists(t *testing.T) {
	f := newFake()
	s := bench(t, f, t.TempDir(), newClock())
	for i := 0; i < dailyCap; i++ {
		if code, _ := post(s, openBody(testAddr(2000+i)), peerN(i)); code != 200 {
			t.Fatalf("opening %d: %d", i, code)
		}
	}
	f.mu.Lock()
	f.accounts[testAddr(2099)] = true
	f.mu.Unlock()
	code, doc := post(s, openBody(testAddr(2099)), peerN(251))
	if code != 409 || doc["error"] != errAlreadyExists || f.sendCount() != dailyCap {
		t.Fatalf("an existing account on a full day: %d %v, %d sends; want 409 already_exists and %d sends", code, doc, f.sendCount(), dailyCap)
	}
	if code, doc := post(s, openBody(testAddr(2098)), peerN(252)); code != 429 || doc["error"] != errDailyCap {
		t.Fatalf("a new address on a full day: %d %v, want 429 daily_cap", code, doc)
	}
}

// A send that never reaches a block gives the day its place back, but not its source: one client asking again and
// again would otherwise take every broadcast of the day, and then the service would answer unavailable to all.
func TestAReleasedSendStillCountsAgainstItsSource(t *testing.T) {
	f := newFake()
	f.outcome = "lost"
	clk := newClock()
	dir := t.TempDir()
	s := bench(t, f, dir, clk)
	for i := 0; i < maxBroadcastsPerDay+3; i++ {
		post(s, openBody(testAddr(2100)), "198.51.100.9:1")
	}
	if n := f.sendCount(); n != perSourceCap {
		t.Fatalf("one source asking for one lost address: %d broadcasts, want %d", n, perSourceCap)
	}
	// The count is on disk: a restart the same day keeps it.
	s = bench(t, f, dir, clk)
	if code, doc := post(s, openBody(testAddr(2101)), "198.51.100.9:1"); code != 429 || doc["error"] != errDailyCap {
		t.Fatalf("the same source, another address: %d %v, want 429 daily_cap", code, doc)
	}
	f.mu.Lock()
	f.outcome = "included"
	f.mu.Unlock()
	if code, doc := post(s, openBody(testAddr(2100)), "198.51.100.10:1"); code != 200 {
		t.Fatalf("another client afterwards: %d %v, want 200", code, doc)
	}
	if n := s.ledger.countDay(s.today()); n != 1 {
		t.Fatalf("the day counts %d places, want 1: a released send gives its place back to the day", n)
	}
	// The next UTC day, the source starts again from zero.
	clk.add(24 * time.Hour)
	if code, doc := post(s, openBody(testAddr(2102)), "198.51.100.9:1"); code != 200 {
		t.Fatalf("the source the next day: %d %v, want 200", code, doc)
	}
	for day := range s.ledger.doc.Released {
		if day != s.today() {
			t.Fatalf("the released counts of %s are kept on %s", day, s.today())
		}
	}
}

// A 200 always carries the transaction hash the kit reads. When the service never read it (the send's answer was
// unknown and the account appeared), the answer is already_exists: the account is there, its hash is not known.
func TestASuccessAlwaysCarriesItsTxHash(t *testing.T) {
	f := newFake()
	f.outcome = "unknown-included"
	s := bench(t, f, t.TempDir(), newClock())
	code, doc := post(s, openBody(testAddr(2200)), peerN(1))
	if code == 200 {
		if h, _ := doc["txhash"].(string); h == "" {
			t.Fatalf("a 200 with an empty txhash: %v", doc)
		}
	}
	if code != 409 || doc["error"] != errAlreadyExists || f.sendCount() != 1 {
		t.Fatalf("an opening whose hash is unknown: %d %v, %d sends; want 409 already_exists and one send", code, doc, f.sendCount())
	}
	if e := s.ledger.find(testAddr(2200)); e == nil || e.State != stateSent {
		t.Fatalf("the opening is %+v, want sent", e)
	}
	if code, doc := post(s, openBody(testAddr(2200)), peerN(1)); code != 409 || f.sendCount() != 1 {
		t.Fatalf("asking again: %d %v, %d sends; want 409 and no second send", code, doc, f.sendCount())
	}
}
