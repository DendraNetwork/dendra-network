package main

// Shared helpers of the translated suites. Every fake here stands where a chain stood in the
// Python benches: a registry read from a fixed document, a job list, a clock the tests advance.
// Nothing here talks to the network beyond a test server on the loopback address.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
)

// fakeRegistry is the miner registry the benches inject. The table, the state and the reads are
// what the relay can observe.
type fakeRegistry struct {
	mu        sync.Mutex
	table     map[string]string
	pending   map[string]string
	stateV    RegState
	reads     int
	neverRead bool
}

func newFakeRegistry(table map[string]string) *fakeRegistry {
	return &fakeRegistry{table: table, pending: map[string]string{}, stateV: Fees}
}

func muteRegistry() *fakeRegistry {
	f := newFakeRegistry(map[string]string{})
	f.neverRead = true
	f.stateV = NeverRead
	return f
}

func (f *fakeRegistry) operator(minerID string) (string, RegState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.table[minerID], f.stateV
}

func (f *fakeRegistry) state() RegState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.neverRead && f.reads == 0 {
		return NeverRead
	}
	return f.stateV
}

func (f *fakeRegistry) refresh() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	for k, v := range f.pending {
		f.table[k] = v
	}
	f.pending = map[string]string{}
	return true
}

// fakeJobs is the job registry the benches inject: job id to paying client.
type fakeJobs struct {
	mu        sync.Mutex
	table     map[string]string
	stateV    RegState
	truncated bool
	neverRead bool
	reads     int
}

func newFakeJobs(table map[string]string) *fakeJobs {
	return &fakeJobs{table: table, stateV: Fees}
}

func (f *fakeJobs) client(jobID string) (string, RegState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.neverRead && f.reads == 0 {
		return "", NeverRead
	}
	return f.table[jobID], f.stateV
}

func (f *fakeJobs) listTruncated() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.truncated
}

func (f *fakeJobs) state() RegState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.neverRead && f.reads == 0 {
		return NeverRead
	}
	return f.stateV
}

func (f *fakeJobs) refresh() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return true
}

// antireplaySpy counts the calls and records the heights received: that is how an order and a
// provenance are measured, never by re-reading the code.
type antireplaySpy struct {
	*Antireplay
	calls   int
	heights []uint64
}

func newAntireplaySpy(clock func() float64) *antireplaySpy {
	a, _ := newAntireplay(clock, 600, 200)
	return &antireplaySpy{Antireplay: a}
}

func (s *antireplaySpy) verify(key []byte, height SealedHeight, digest []byte, head *uint64) replayVerdict {
	s.calls++
	s.heights = append(s.heights, uint64(height))
	return s.Antireplay.verify(key, height, digest, head)
}

// testKey is one ephemeral key of the suites, with its compressed public form and its address.
type testKey struct {
	sk      *secp256k1.PrivKey
	pub     []byte
	address string
}

func newTestKey(t *testing.T) testKey {
	t.Helper()
	sk := secp256k1.GenPrivKey()
	pub := sk.PubKey().Bytes()
	address, err := addressFromPubkey(pub, defaultHRP)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{sk: sk, pub: pub, address: address}
}

// signMessage signs one canonical message through the carrier: ECDSA over the sha256 of the amino
// document built from the message digest, in the compact r||s form the relay verifies.
func (k testKey) signMessage(t *testing.T, kind, key string, body []byte, miner string, height uint64,
	acct, seq string) []byte {
	t.Helper()
	message, err := canonicalMessage(kind, key, body, miner, height)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(message)
	doc, err := aminoDocForDigest(sum[:], k.address, acct, seq, domainChainID)
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := k.sk.Sign(doc)
	return sig
}

// signCanonical is the header set an honest writer sends for one deposit.
func (k testKey) signCanonical(t *testing.T, kind, key string, body []byte, miner string, height uint64,
	acct, seq string) http.Header {
	t.Helper()
	sig := k.signMessage(t, kind, key, body, miner, height, acct, seq)
	h := http.Header{}
	h.Set(headerMiner, miner)
	h.Set(headerHeight, fmt.Sprintf("%d", height))
	h.Set(headerPubkey, base64.StdEncoding.EncodeToString(k.pub))
	h.Set(headerSig, base64.StdEncoding.EncodeToString(sig))
	h.Set(headerAcct, acct)
	h.Set(headerSeq, seq)
	return h
}

// digestHexOf is the memo an honest write commits to.
func digestHexOf(kind, key string, body []byte, miner string, height uint64) string {
	_, d, _ := messageDigest(kind, key, body, miner, height)
	return hex.EncodeToString(d)
}

// newTestRelay builds a relay for one test: a store in a temporary directory, a small budget the
// test can raise or lower, and a clock the test can set. The config is mutated before the relay
// is built, so nothing is read from the process environment.
func newTestRelay(t *testing.T, mutate func(*config)) *relay {
	t.Helper()
	dir := t.TempDir()
	cfg := loadConfig(func(string) string { return "" }, dir)
	cfg.storeDir = filepath.Join(dir, "store")
	cfg.rateMax = 100000
	if mutate != nil {
		mutate(&cfg)
	}
	r := newRelay(cfg)
	if _, err := r.bootStore(); err != nil {
		t.Fatalf("the test store did not open: %v", err)
	}
	return r
}

// testServer runs a relay over an ephemeral loopback port and shuts it down with the test.
func testServer(t *testing.T, r *relay) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

// readFileOf is os.ReadFile with the error wrapped for t.Fatal.
func readFileOf(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// callReq issues one HTTP request against a test server and answers the status, the body and the
// headers, whatever the code: a refusal is an answer, never an error.
func callReq(t *testing.T, base, method, path string, body []byte, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, base+"/"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b, resp.Header
}

// postBody is the one-line POST the suites repeat.
func postBody(t *testing.T, base, path string, body []byte, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	return callReq(t, base, http.MethodPost, path, body, headers)
}

// getBody is the one-line GET the suites repeat.
func getBody(t *testing.T, base, path string, headers map[string]string) (int, []byte, http.Header) {
	t.Helper()
	return callReq(t, base, http.MethodGet, path, nil, headers)
}
