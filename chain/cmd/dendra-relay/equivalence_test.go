package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestEquivalenceUnixStoreErrorNames(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{syscall.ENOTDIR, "NotADirectoryError"},
		{syscall.EISDIR, "IsADirectoryError"},
	} {
		wrapped := &os.PathError{Op: "open", Path: "fixture", Err: tc.err}
		if got := errTypeName(wrapped); got != tc.want {
			t.Errorf("%v: got %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestEquivalenceHeaderHeights(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		code int
		why  string
	}{
		{"1_0", 200, ""},
		{"-1", 401, reasonMalformed + " (canonical message impossible: height out of U64 range: -1)"},
		{"18446744073709551616", 401, reasonMalformed + " (canonical message impossible: height out of U64 range: 18446744073709551616)"},
		{"1__0", 401, "malformed (ValueError)"},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			k := newTestKey(t)
			r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
			r.registry = newFakeRegistry(map[string]string{"m1": k.address})
			srv := testServer(t, r)
			body := []byte(`{}`)
			h := swHeaders(t, k, "pub", "m1", body, "m1", 10)
			h[headerHeight] = tc.raw
			code, data, _ := postBody(t, srv.URL, "pub/m1", body, h)
			if code != tc.code || tc.why != "" && !strings.Contains(string(data), tc.why) {
				t.Fatalf("%d %s", code, data)
			}
		})
	}
}

func TestEquivalenceMissingMinerTail(t *testing.T) {
	k := newTestKey(t)
	r := newTestRelay(t, func(c *config) { c.signMode = "enforce" })
	srv := testServer(t, r)
	body := []byte(`{}`)
	h := swHeaders(t, k, "res", "bad-key", body, "m1", 10)
	code, data, _ := postBody(t, srv.URL, "res/bad-key", body, h)
	if code != 401 || !strings.Contains(string(data), "under None,") {
		t.Fatalf("%d %s", code, data)
	}
}

func TestEquivalenceQueryDecoding(t *testing.T) {
	r := newTestRelay(t, nil)
	srv := testServer(t, r)
	code, data, headers := getBody(t, srv.URL, "list?%73uffix=__m1", nil)
	if code != 200 || headers.Get(listSuffixHeader) != "__m1" {
		t.Fatalf("encoded name: %d %s", code, data)
	}
	code, data, _ = getBody(t, srv.URL, "list?suffix=%ZZ", nil)
	if code != 400 || !strings.Contains(string(data), "must appear once") {
		t.Fatalf("broken percent escape: %d %s", code, data)
	}
}

func TestEquivalenceEmptyJobName(t *testing.T) {
	_, err := jobFromKey("__m1", "m1")
	if err == nil || err.Error() != "key '__m1': empty jobId" {
		t.Fatalf("%v", err)
	}
}

func TestEquivalenceNullJobState(t *testing.T) {
	if state, ok := jobStateFromDoc([]byte(`{"job":{"job_id":"j","state":null}}`), "j"); ok {
		t.Fatalf("null state read as %q", state)
	}
	if state, ok := jobStateFromDoc([]byte(`{"job":{"job_id":"j"}}`), "j"); !ok || state != "" {
		t.Fatalf("absent state: %q, %v", state, ok)
	}
}

func TestEquivalenceEmptyBindRefuses(t *testing.T) {
	env := mapGetter{"DENDRA_RELAY_HOST": "", "DENDRA_RELAY_STORE": t.TempDir()}
	lookup := func(key string) (string, bool) { value, ok := env[key]; return value, ok }
	var stdout, stderr bytes.Buffer
	if code := run([]string{"-1"}, env.Get, &stdout, &stderr, lookup); code != 2 || !strings.Contains(stderr.String(), "non-local bind") {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
}

func TestEquivalenceExactAmounts(t *testing.T) {
	large := "1208925819614629174706176"
	cfg := loadConfig(mapGetter{requestPriceVar: large}.Get, ".")
	if cfg.requestPriceValue().String() != large {
		t.Fatalf("price: %s", cfg.requestPriceValue())
	}
	r := newTestRelay(t, func(c *config) { *c = cfg; c.storeDir = t.TempDir() })
	var out strings.Builder
	r.statsDoc().marshal(&out)
	if !strings.Contains(out.String(), `"request_price_udndr":`+large) {
		t.Fatalf("price in stats: %s", out.String())
	}
	for _, raw := range []string{large, `"` + large + `"`} {
		fee, ok := jobFeeFromDoc([]byte(`{"job":{"job_id":"j","fee":`+raw+`}}`), "j")
		if !ok || fee.String() != large {
			t.Fatalf("fee: %s, %v", fee, ok)
		}
	}
	if _, ok := jobFeeFromDoc([]byte(`{"job":{"job_id":"j","fee":null}}`), "j"); ok {
		t.Fatal("null fee accepted")
	}
	if fee, ok := jobFeeFromDoc([]byte(`{"job":{"job_id":"j","fee":-0}}`), "j"); !ok || fee.Sign() != 0 {
		t.Fatalf("negative zero fee: %s, %v", fee, ok)
	}
}

func TestEquivalenceKitIntegerTypes(t *testing.T) {
	for _, raw := range []string{"3.0", "3e0", "true", `"3"`, "null", "-1"} {
		if _, ok := declaredKitVersion([]byte(`{"kit_version":` + raw + `}`)); ok {
			t.Errorf("accepted %s", raw)
		}
	}
	if value, ok := declaredKitVersion([]byte(`{"kit_version":1208925819614629174706176}`)); !ok || value < 3 {
		t.Fatalf("large integer: %d, %v", value, ok)
	}
	if value, ok := declaredKitVersion([]byte(`{"kit_version":-0}`)); !ok || value != 0 {
		t.Fatalf("negative zero kit: %d, %v", value, ok)
	}
}

func TestEquivalenceCacheLRU(t *testing.T) {
	r := newTestRelay(t, nil)
	c := r.listCache
	c.maxEntries = 3
	for i := 0; i < 8; i++ {
		if err := r.put("pub", "m1", []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
		c.answer(r.store, "m1")
	}
	if len(c.order) != 1 {
		t.Fatalf("replacements grew order to %d", len(c.order))
	}
	c.answer(r.store, "a")
	c.answer(r.store, "b")
	c.answer(r.store, "m1")
	c.answer(r.store, "c")
	if _, ok := c.slots["m1"]; !ok {
		t.Fatal("recent hit was evicted")
	}
}
