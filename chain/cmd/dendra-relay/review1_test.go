package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestReviewAttestation(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	measure := map[string]any{"model": "example", "version": 1}
	b, _ := json.Marshal(measure)
	digest := sha256.Sum256(b)
	h := hex.EncodeToString(digest[:])
	att := map[string]any{"schema": "dendra-modea-attest-1", "miner_id": "m1", "measured_hash": h, "measure": measure, "attest_pubkey": hex.EncodeToString(pub), "signature": hex.EncodeToString(ed25519.Sign(priv, digest[:]))}
	r := newTestRelay(t, func(c *config) { c.attestAllow = map[string]bool{h: true} })
	deposit := func() {
		b, _ := json.Marshal(att)
		if err := r.put("attest", "m1", b); err != nil {
			t.Fatal(err)
		}
	}
	deposit()
	if !r.attestOK("m1") {
		t.Error("valid attestation refused")
	}
	att["measure"] = map[string]any{"model": "changed"}
	deposit()
	if r.attestOK("m1") {
		t.Error("modified measure accepted")
	}
	att["measure"] = measure
	att["signature"] = hex.EncodeToString(make([]byte, 64))
	deposit()
	if r.attestOK("m1") {
		t.Error("invalid signature accepted")
	}
}

func TestReviewRounding(t *testing.T) {
	if got := pyRound(2.5, 0); got != 2 {
		t.Fatalf("round 2.5 = %v", got)
	}
}

func TestReviewRegistryEmptyFails(t *testing.T) {
	c := newRegistryCache(func() ([]byte, error) { return []byte(`{"miner":[]}`), nil }, func() float64 { return 1 }, 300)
	if c.refresh() || c.state() != NeverRead {
		t.Fatal("empty registry was accepted")
	}
}

func TestReviewRegistryAliasesAndLookupExpiry(t *testing.T) {
	now := 10.0
	reads := 0
	j := newJobRegistry(func() ([]byte, error) { return []byte(`{"jobs":[{"id":"j1","client":"a"}]}`), nil }, func() float64 { return now }, 5, func(id string) ([]byte, error) {
		reads++
		if reads == 1 {
			return []byte(`{"job":{"job_id":"j2","client":"old"}}`), nil
		}
		return []byte(`{"job":{"job_id":"j2","client":"new"}}`), nil
	})
	if !j.refresh() {
		t.Fatal("valid jobs alias refused")
	}
	if got, _ := j.client("j2"); got != "old" {
		t.Fatalf("first lookup: %q", got)
	}
	now += 6
	if got, _ := j.client("j2"); got != "new" {
		t.Fatalf("expired lookup: %q", got)
	}
}

func TestReviewRefusalOrder(t *testing.T) {
	r := newTestRelay(t, nil)
	r.addRefusal("Z")
	r.addRefusal("A")
	var b strings.Builder
	r.statsDoc().marshal(&b)
	if !strings.Contains(b.String(), `"refusals":{"Z":1,"A":1}`) {
		t.Fatalf("wrong order: %s", b.String())
	}
}

func TestReviewHeightPlus(t *testing.T) {
	k := newTestKey(t)
	r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	r.registry = newFakeRegistry(map[string]string{"m1": k.address})
	body := []byte(`{"x":1}`)
	h := swHeaders(t, k, "pub", "m1", body, "m1", 7)
	h[headerHeight] = "+7"
	srv := testServer(t, r)
	status, _, _ := postBody(t, srv.URL, "pub/m1", body, h)
	if status != 200 {
		t.Fatalf("plus height: %d", status)
	}
}

func TestReviewInvalidRate(t *testing.T) {
	for _, name := range []string{"DENDRA_RELAY_RATE", "DENDRA_RELAY_WINDOW"} {
		vars := mapGetter{name: "bad", "DENDRA_RELAY_STORE": t.TempDir()}
		var out, errout bytes.Buffer
		if code := run(nil, vars.Get, &out, &errout); code != 1 {
			t.Fatalf("%s exit = %d", name, code)
		}
	}
}

func TestReviewStoreErrorNames(t *testing.T) {
	if got := errTypeName(&os.PathError{Op: "open", Path: "missing", Err: os.ErrNotExist}); got != "FileNotFoundError" {
		t.Fatalf("missing: %s", got)
	}
	if got := errTypeName(&os.PathError{Op: "open", Path: "denied", Err: os.ErrPermission}); got != "PermissionError" {
		t.Fatalf("permission: %s", got)
	}
}

func TestReviewMeasureFloat(t *testing.T) {
	var measure any
	dec := json.NewDecoder(strings.NewReader(`{"a":1.0,"z":0.00001}`))
	dec.UseNumber()
	if err := dec.Decode(&measure); err != nil {
		t.Fatal(err)
	}
	got, err := pythonJSON(measure)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"a":1.0,"z":1e-05}` {
		t.Fatalf("canonical measure: %s", got)
	}
}

func TestReviewEmptyRate(t *testing.T) {
	t.Setenv("DENDRA_RELAY_RATE", "")
	cfg := loadConfig(os.Getenv, ".", os.LookupEnv)
	if cfg.startErr == "" {
		t.Fatal("empty rate accepted")
	}
}

func TestReviewHighSMatchesChain(t *testing.T) {
	sk := secp256k1.GenPrivKey()
	msg := []byte("sample")
	sig, err := sk.Sign(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !sk.PubKey().VerifySignature(msg, sig) {
		t.Fatal("low-S signature refused")
	}
	order, _ := new(big.Int).SetString("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141", 16)
	high := new(big.Int).Sub(order, new(big.Int).SetBytes(sig[32:]))
	highSig := append([]byte(nil), sig...)
	high.FillBytes(highSig[32:])
	if sk.PubKey().VerifySignature(msg, highSig) || carrierVerifies(sk.PubKey().Bytes(), highSig, msg) {
		t.Fatal("high-S signature accepted")
	}
}

func TestReviewUnsupportedMethod(t *testing.T) {
	r := newTestRelay(t, func(c *config) { c.token = "token" })
	srv := testServer(t, r)
	req, _ := http.NewRequest("PUT", srv.URL+"/pub/m1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 501 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("status=%d content type=%s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

func TestReviewWindowSpecialFloat(t *testing.T) {
	for _, raw := range []string{"nan", "inf", "-inf"} {
		cfg := loadConfig(mapGetter{"DENDRA_RELAY_WINDOW": raw}.Get, ".")
		if cfg.startErr != "" {
			t.Errorf("%q refused: %s", raw, cfg.startErr)
		}
	}
}
