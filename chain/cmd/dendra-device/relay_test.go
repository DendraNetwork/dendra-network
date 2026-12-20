package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// The signed deposit is the one place the device and the real relay must agree to the byte. The
// vector in testdata is produced here and read by the relay's own test
// (cmd/dendra-relay/device_vector_test.go), which feeds it to the relay's verifier: a change to
// either side that the other does not follow turns one of the two tests red. DENDRA_DEVICE_WRITE_VECTOR=1
// rewrites the file from this side.

type relayVector struct {
	Phrase   string            `json:"phrase"`
	Kind     string            `json:"kind"`
	Key      string            `json:"key"`
	MinerID  string            `json:"miner_id"`
	Body     string            `json:"body"`
	Height   uint64            `json:"height"`
	Account  uint64            `json:"account_number"`
	Sequence uint64            `json:"sequence"`
	Message  string            `json:"message_hex"`
	Carrier  string            `json:"carrier"`
	Headers  map[string]string `json:"headers"`
}

const vectorPath = "testdata/relay_write_vector.json"

func buildVector(t *testing.T) relayVector {
	t.Helper()
	v := relayVector{Phrase: pinned12, Kind: "req", Key: "jobabc123__miner1", MinerID: "miner1",
		Body: `{"client_eph_pk":"00","nonce":"11","ct":"22","max_out":512}`, Height: 1234, Account: 7, Sequence: 3}
	key, err := keyFromPhrase(v.Phrase)
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := addressOf(key)
	msg := canonicalRelayMessage(v.Kind, v.Key, []byte(v.Body), v.MinerID, v.Height)
	v.Message = hex.EncodeToString(msg)
	h, err := relayWriteHeaders(key, v.Kind, v.Key, []byte(v.Body), v.MinerID, v.Height, account{v.Account, v.Sequence})
	if err != nil {
		t.Fatal(err)
	}
	v.Headers = h
	digest := sha256.Sum256(msg)
	doc, err := aminoCarrier(digest[:], addr, account{v.Account, v.Sequence})
	if err != nil {
		t.Fatal(err)
	}
	v.Carrier = string(doc)
	return v
}

func TestRelayWriteVectorIsTheOneTheRelayReads(t *testing.T) {
	got := buildVector(t)
	if os.Getenv("DENDRA_DEVICE_WRITE_VECTOR") == "1" {
		out, _ := json.MarshalIndent(got, "", "  ")
		if err := os.MkdirAll(filepath.Dir(vectorPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorPath, append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(vectorPath)
	if err != nil {
		t.Fatalf("%v: write it with DENDRA_DEVICE_WRITE_VECTOR=1", err)
	}
	var want relayVector
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if got.Message != want.Message || got.Carrier != want.Carrier {
		t.Fatalf("the canonical message or the carrier document changed:\n got %s\nwant %s\n got %s\nwant %s", got.Message, want.Message, got.Carrier, want.Carrier)
	}
	for k, v := range want.Headers {
		if got.Headers[k] != v {
			t.Errorf("header %s = %q, want %q (secp256k1 signing is deterministic)", k, got.Headers[k], v)
		}
	}
}

func TestRelayClientReadsThePriceAndTheAnswerAndRefusesWhatIsOdd(t *testing.T) {
	cases := map[string]struct {
		body   string
		status int
		price  int64
		fails  bool
	}{
		"a price":      {`{"request_price_udndr":1000}`, 200, 1000, false},
		"no price":     {`{"request_price_udndr":null}`, 200, 0, false},
		"a string":     {`{"request_price_udndr":"1000"}`, 200, 1000, false},
		"zero":         {`{"request_price_udndr":0}`, 200, 0, true},
		"negative":     {`{"request_price_udndr":-1}`, 200, 0, true},
		"a fraction":   {`{"request_price_udndr":1.5}`, 200, 0, true},
		"absent":       {`{}`, 200, 0, true},
		"not json":     {`nope`, 200, 0, true},
		"a server err": {`{"request_price_udndr":1000}`, 500, 0, true},
	}
	for name, c := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			w.Write([]byte(c.body))
		}))
		r := &relay{base: srv.URL, http: newHTTPClient()}
		got, err := r.requestPrice(context.Background())
		srv.Close()
		if (err != nil) != c.fails || (!c.fails && got != c.price) {
			t.Errorf("%s: %d, %v", name, got, err)
		}
	}
	for name, body := range map[string]string{"not hex": `{"nonce":"zz","ct":"00"}`, "empty": `{"nonce":"","ct":""}`, "not json": `x`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		r := &relay{base: srv.URL, http: newHTTPClient()}
		if a, err := r.answer(context.Background(), "job1__m1"); err == nil {
			t.Errorf("%s: answer accepted: %+v", name, a)
		}
		srv.Close()
	}
}
