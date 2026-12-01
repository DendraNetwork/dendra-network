package main

// Translated from test_relay_list_filter.py, the relay half: the filtered work queue returns every
// kind, each reduced to the keys ending with the suffix, says which suffix it applied, and answers
// 304 while that slice is unchanged. A parameter the route does not read is refused, never
// ignored. The byte budget answers 507 over HTTP. The client half of the suite reads a Python
// client that is outside this command; it is recorded in EQUIVALENCE.md as not translated.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestListFilterServesTheSlice(t *testing.T) {
	// test_relay_list_filter.py part 1: the slice, its echo header, its validator.
	r := newTestRelay(t, nil)
	srv := testServer(t, r)
	A, B := "__dm1alpha", "__dm1bravo"
	for _, c := range []struct{ kind, key string }{
		{"req", "job1" + A}, {"req", "job2" + A}, {"req", "job3" + B},
		{"res", "job1" + A}, {"reveal", "job9__dm1bravo" + A}, {"reveal", "job9__dm1alpha" + B},
	} {
		if code, _, _ := postBody(t, srv.URL, c.kind+"/"+c.key, []byte(`{"ct":"x"}`), nil); code != http.StatusOK {
			t.Fatalf("deposit %s/%s: %d", c.kind, c.key, code)
		}
	}
	code, body, hdr := getBody(t, srv.URL, "list?suffix="+A, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /list?suffix with no token: %d", code)
	}
	var doc map[string][]string
	json.Unmarshal(body, &doc)
	if len(doc) != len(storeKinds) {
		t.Fatalf("every kind is named, even empty: %d", len(doc))
	}
	if strings.Join(doc["req"], ",") != "job1"+A+",job2"+A {
		t.Fatalf("req holds %v", doc["req"])
	}
	if strings.Join(doc["res"], ",") != "job1"+A || strings.Join(doc["reveal"], ",") != "job9__dm1bravo"+A {
		t.Fatalf("res and reveal: %v %v", doc["res"], doc["reveal"])
	}
	if hdr.Get(listSuffixHeader) != A {
		t.Fatalf("the relay does not say which suffix it applied: %q", hdr.Get(listSuffixHeader))
	}
	tag := hdr.Get("ETag")
	if !strings.HasPrefix(tag, "\"") || len(tag) <= 10 {
		t.Fatalf("the slice carries no strong validator: %q", tag)
	}
	// The same slice revalidated: 304 with no body.
	code, body, _ = getBody(t, srv.URL, "list?suffix="+A, map[string]string{"If-None-Match": tag})
	if code != http.StatusNotModified || len(body) != 0 {
		t.Fatalf("the revalidation: %d %q", code, body)
	}
	// Another miner's new job leaves A's slice unchanged.
	postBody(t, srv.URL, "req/job4"+B, []byte(`{"ct":"x"}`), nil)
	if code, _, _ = getBody(t, srv.URL, "list?suffix="+A, map[string]string{"If-None-Match": tag}); code != http.StatusNotModified {
		t.Fatalf("another miner's job changed A's validator: %d", code)
	}
	// A weak form of the same tag compares on the tag.
	if code, _, _ = getBody(t, srv.URL, "list?suffix="+A, map[string]string{"If-None-Match": "W/" + tag}); code != http.StatusNotModified {
		t.Fatalf("the weak form: %d", code)
	}
	// A's own new job: 200, under a new validator.
	postBody(t, srv.URL, "req/job5"+A, []byte(`{"ct":"x"}`), nil)
	code, body, hdr = getBody(t, srv.URL, "list?suffix="+A, map[string]string{"If-None-Match": tag})
	if code != http.StatusOK {
		t.Fatalf("A's own new job: %d", code)
	}
	json.Unmarshal(body, &doc)
	found := false
	for _, k := range doc["req"] {
		if k == "job5"+A {
			found = true
		}
	}
	if !found || hdr.Get("ETag") == tag {
		t.Fatalf("the new job is not in the body, or the validator did not change")
	}
	// The star is not honoured: it would freeze a changing slice.
	if code, _, _ = getBody(t, srv.URL, "list?suffix="+A, map[string]string{"If-None-Match": "*"}); code != http.StatusOK {
		t.Fatalf("If-None-Match: * was honoured: %d", code)
	}
	// The unfiltered queue is unchanged, and revalidable too.
	code, body, hdr = getBody(t, srv.URL, "list", nil)
	json.Unmarshal(body, &doc)
	var reqs []string
	for _, k := range doc["req"] {
		reqs = append(reqs, k)
	}
	if strings.Join(reqs, ",") != "job1"+A+",job2"+A+",job3"+B+",job4"+B+",job5"+A {
		t.Fatalf("the full queue: %v", doc["req"])
	}
	if hdr.Get(listSuffixHeader) != "" {
		t.Fatalf("the full queue echoes a suffix: %q", hdr.Get(listSuffixHeader))
	}
	if code, _, _ = getBody(t, srv.URL, "list", map[string]string{"If-None-Match": hdr.Get("ETag")}); code != http.StatusNotModified {
		t.Fatalf("the full queue is not revalidable: %d", code)
	}
}

func TestListFilterRefusesUnknownParameters(t *testing.T) {
	// test_relay_list_filter.py: a parameter the route does not read is refused, never ignored.
	r := newTestRelay(t, nil)
	srv := testServer(t, r)
	A := "__dm1alpha"
	postBody(t, srv.URL, "req/job1"+A, []byte(`{"ct":"x"}`), nil)
	for name, q := range map[string]string{
		"empty":              "suffix=",
		"twice":              "suffix=" + A + "&suffix=" + A,
		"unknown":            "foo=1",
		"too long":           "suffix=" + strings.Repeat("a", 129),
		"a slash":            "suffix=a%2Fb",
		"known plus unknown": "suffix=" + A + "&foo=1",
		"a bare field":       "suffix",
		"five fields":        "a=1&b=2&c=3&d=4&e=5",
	} {
		if code, _, _ := getBody(t, srv.URL, "list?"+q, nil); code != http.StatusBadRequest {
			t.Fatalf("%s (%s): %d, want 400", name, q, code)
		}
	}
	if code, _, _ := getBody(t, srv.URL, "req/job1"+A+"?x=1", nil); code != http.StatusBadRequest {
		t.Fatalf("GET a key with a query: %d, want 400", code)
	}
	if code, _, _ := getBody(t, srv.URL, "req/job1"+A, nil); code != http.StatusOK {
		t.Fatalf("GET a key without a query: %d", code)
	}
}

func TestListFilterByteBudgetOverHTTP(t *testing.T) {
	// test_relay_list_filter.py: the byte budget answers 507 over HTTP, and /stats names the full
	// kind in alarm, with no key anywhere in the document.
	r := newTestRelay(t, nil)
	srv := testServer(t, r)
	A := "__dm1alpha"
	body := []byte(`{"ct":"x"}`)
	r.put("req", "job1"+A, body)
	r.store.mu.Lock()
	r.cfg.kindBudget = r.store.used["req"] + costOf("job6"+A, body)
	r.store.mu.Unlock()
	if code, _, _ := postBody(t, srv.URL, "req/job6"+A, body, nil); code != http.StatusOK {
		t.Fatalf("a deposit that fits the budget to the byte: %d", code)
	}
	code, respBody, _ := postBody(t, srv.URL, "req/job7"+A, body, nil)
	if code != http.StatusInsufficientStorage || !strings.Contains(string(respBody), "refused rather than erasing") {
		t.Fatalf("one byte-worth more: %d %s", code, respBody)
	}
	code, statsBody, _ := getBody(t, srv.URL, "stats", nil)
	if code != http.StatusOK {
		t.Fatal(code)
	}
	var st struct {
		Alarm          []string `json:"alarm"`
		LegacyEntryCap int64    `json:"legacy_entry_cap"`
	}
	json.Unmarshal(statsBody, &st)
	full := false
	for _, k := range st.Alarm {
		if k == "req" {
			full = true
		}
	}
	if !full {
		t.Fatalf("/stats does not name the full kind: %v", st.Alarm)
	}
	if st.LegacyEntryCap <= 0 {
		t.Fatalf("the exporter's field is gone: %d", st.LegacyEntryCap)
	}
	raw := string(statsBody)
	for _, leak := range []string{"dm1alpha", "job6", "job7"} {
		if strings.Contains(raw, leak) {
			t.Fatalf("/stats carries an identifier (%s)", leak)
		}
	}
}

func TestListFilterAgedEntriesLeaveTheSlice(t *testing.T) {
	// The eviction half of the suite's ETag story, on the age side: an entry past the retention
	// leaves the slice at the next deposit, and the validator changes with it.
	r := newTestRelay(t, func(c *config) { c.retention = 1000 })
	srv := testServer(t, r)
	A := "__dm1old"
	postBody(t, srv.URL, "req/old"+A, []byte(`{"ct":"x"}`), nil)
	_, _, hdr := getBody(t, srv.URL, "list?suffix="+A, nil)
	tag := hdr.Get("ETag")
	r.store.mu.Lock()
	if e, ok := r.store.kinds["req"].entries["old"+A]; ok {
		e.ts = float64(time.Now().Add(-2*time.Hour).UnixNano()) / 1e9
	}
	r.store.mu.Unlock()
	postBody(t, srv.URL, "req/keep"+A, []byte(`{"ct":"y"}`), nil)
	code, body, hdr2 := getBody(t, srv.URL, "list?suffix="+A, map[string]string{"If-None-Match": tag})
	if code != http.StatusOK {
		t.Fatalf("the aged entry left and the validator did not move: %d", code)
	}
	var doc map[string][]string
	json.Unmarshal(body, &doc)
	for _, k := range doc["req"] {
		if k == "old"+A {
			t.Fatalf("the aged key is still listed")
		}
	}
	if hdr2.Get("ETag") == tag {
		t.Fatalf("the validator did not change")
	}
}
