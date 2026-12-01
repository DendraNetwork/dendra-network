package main

// Translated from tests/test_relay_list_cache.py: the /list cache and the store version that
// invalidates it. The scenarios hold that each mutation path of the relay (a write, an age
// eviction, a boot reload) changes what the next /list says, and that an unchanged store answers
// from the cache, a 304 included. The structural syntax-tree check of the suite reads the Python source;
// here the bump is one method called under the store lock, and the scenarios are the check.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// listScenarioRun resets the store of the relay and runs one scenario, answering "" when the relay
// is right or the description of the stale answer.
func listScenarioRun(t *testing.T, r *relay, dir string, scenario func(r *relay) string) string {
	t.Helper()
	r.cfg.storeDir = dir
	if _, err := r.bootStore(); err != nil {
		t.Fatal(err)
	}
	return scenario(r)
}

func reqKeysOf(t *testing.T, r *relay, suffix string) []string {
	t.Helper()
	body, _ := r.listCache.answer(r.store, suffix)
	var doc map[string][]string
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	return doc["req"]
}

func TestListCacheEveryMutationIsListed(t *testing.T) {
	// tests/test_relay_list_cache.py::test_shipped_relay_lists_every_mutation, scenarios write,
	// eviction and boot.
	r := newTestRelay(t, nil)
	base := t.TempDir()

	write := func(r *relay) string {
		r.put("req", "j1__mA", []byte("x"))
		reqKeysOf(t, r, "__mA")
		reqKeysOf(t, r, "")
		r.put("req", "j2__mA", []byte("x"))
		for _, k := range reqKeysOf(t, r, "__mA") {
			if k == "j2__mA" {
				return ""
			}
		}
		return "a new deposit is missing from /list"
	}
	eviction := func(r *relay) string {
		r.cfg.retention = 60
		r.put("req", "old__mA", []byte("x"))
		r.put("req", "keep__mA", []byte("y"))
		r.store.mu.Lock()
		if e, ok := r.store.kinds["req"].entries["old__mA"]; ok {
			e.ts = float64(time.Now().Add(-time.Hour).UnixNano()) / 1e9
		}
		r.store.mu.Unlock()
		if r.get("req", "old__mA") == nil {
			return "setup: the old key should still be listed before an eviction"
		}
		// The second deposit of keep carries identical bytes on a write-once kind: it writes
		// nothing, so only the age eviction it triggers can change the queue.
		r.put("req", "keep__mA", []byte("y"))
		if _, ok := r.store.kinds["req"].entries["old__mA"]; ok {
			return "setup: the eviction did not run"
		}
		for _, k := range reqKeysOf(t, r, "__mA") {
			if k == "old__mA" {
				return "an evicted key is still listed"
			}
		}
		return ""
	}
	boot := func(r *relay) string {
		r.put("req", "a__mA", []byte("x"))
		reqKeysOf(t, r, "__mA")
		if err := r.disk.write("req", "b__mA", []byte("x"), "", float64(time.Now().UnixNano())/1e9); err != nil {
			t.Fatal(err)
		}
		if _, err := r.bootStore(); err != nil {
			t.Fatal(err)
		}
		for _, k := range reqKeysOf(t, r, "__mA") {
			if k == "b__mA" {
				return ""
			}
		}
		return "a key reloaded from disk is missing from /list"
	}
	for name, scenario := range map[string]func(r *relay) string{
		"write": write, "eviction": eviction, "boot": boot,
	} {
		if why := listScenarioRun(t, r, base+"/"+name, scenario); why != "" {
			t.Fatalf("%s: %s", name, why)
		}
	}
}

func TestListCacheUnchangedStoreServedFromCache(t *testing.T) {
	// tests/test_relay_list_cache.py::test_unchanged_store_is_served_from_the_cache_and_
	// revalidates_with_304.
	r := newTestRelay(t, nil)
	r.put("req", "j1__mA", []byte("x"))
	r.put("req", "j2__mB", []byte("x"))
	srv := testServer(t, r)
	code, body, hdr := getBody(t, srv.URL, "list?suffix=__mA", nil)
	if code != http.StatusOK {
		t.Fatal(code)
	}
	var doc map[string][]string
	json.Unmarshal(body, &doc)
	if strings.Join(doc["req"], ",") != "j1__mA" {
		t.Fatalf("the slice: %v", doc["req"])
	}
	tag := hdr.Get("ETag")
	_, builds, _ := r.listCache.stats()
	code, body, hdr2 := getBody(t, srv.URL, "list?suffix=__mA", map[string]string{"If-None-Match": tag})
	if code != http.StatusNotModified || len(body) != 0 || hdr2.Get("ETag") != tag {
		t.Fatalf("the revalidation: %d %q", code, body)
	}
	code, _, _ = getBody(t, srv.URL, "list?suffix=__mA", nil)
	if code != http.StatusOK {
		t.Fatal(code)
	}
	hits, builds2, _ := r.listCache.stats()
	if builds2 != builds {
		t.Fatalf("an unchanged store was scanned again: %d -> %d", builds, builds2)
	}
	if hits != 2 {
		t.Fatalf("the hit was not counted: %d", hits)
	}
	r.put("req", "j3__mA", []byte("x"))
	code, body, hdr3 := getBody(t, srv.URL, "list?suffix=__mA", map[string]string{"If-None-Match": tag})
	if code != http.StatusOK {
		t.Fatal(code)
	}
	json.Unmarshal(body, &doc)
	if strings.Join(doc["req"], ",") != "j1__mA,j3__mA" || hdr3.Get("ETag") == tag {
		t.Fatalf("after the deposit: %v tag %s -> %s", doc["req"], tag, hdr3.Get("ETag"))
	}
	// Every kind is still named, even empty: the zero of a read queue is never {}.
	var full map[string][]string
	json.Unmarshal(body, &full)
	if len(full) != len(storeKinds) {
		t.Fatalf("the document names %d kinds, want %d", len(full), len(storeKinds))
	}
}

func TestListCacheBoundedInEntriesAndBytes(t *testing.T) {
	// tests/test_relay_list_cache.py::test_cache_is_bounded_in_entries_and_bytes.
	r := newTestRelay(t, nil)
	for i := 0; i < 20; i++ {
		r.put("req", fmt.Sprintf("j%d__m%d", i, i), []byte("x"))
	}
	r.listCache.maxEntries = 5
	for i := 0; i < 20; i++ {
		r.listCache.answer(r.store, fmt.Sprintf("__m%d", i))
	}
	r.listCache.mu.Lock()
	slots := len(r.listCache.slots)
	total := r.listCache.bytes
	r.listCache.mu.Unlock()
	if slots != 5 {
		t.Fatalf("the cache holds %d slots", slots)
	}
	if total <= 0 {
		t.Fatalf("the byte accounting is empty: %d", total)
	}
	oneBody, _ := r.listCache.answer(r.store, "__m19")
	r.listCache.maxBytes = 2 * len(oneBody)
	for i := 0; i < 20; i++ {
		r.listCache.answer(r.store, fmt.Sprintf("__m%d", i))
	}
	r.listCache.mu.Lock()
	total2 := r.listCache.bytes
	r.listCache.mu.Unlock()
	if total2 > r.listCache.maxBytes {
		t.Fatalf("the byte bound does not hold: %d", total2)
	}
	// A body above the byte bound is served and not kept.
	r.listCache.maxBytes = 10
	body, _ := r.listCache.answer(r.store, "")
	if !strings.Contains(string(body), "j0__m0") {
		t.Fatalf("an oversized body was not served")
	}
	r.listCache.mu.Lock()
	_, kept := r.listCache.slots[""]
	r.listCache.mu.Unlock()
	if kept {
		t.Fatalf("an oversized body was kept")
	}
}

func TestListCacheConcurrentWritesAndReads(t *testing.T) {
	// tests/test_relay_list_cache.py::test_concurrent_writes_and_reads_end_on_the_store: readers
	// and writers run together, and the cache never disagrees with the store it copies.
	r := newTestRelay(t, nil)
	stop := make(chan struct{})
	var writers sync.WaitGroup
	for w := 0; w < 3; w++ {
		w := w
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := 0; i < 40; i++ {
				r.put("req", fmt.Sprintf("w%dj%d__mA", w, i), []byte("x"))
			}
		}()
	}
	var readers sync.WaitGroup
	for n := 0; n < 3; n++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					r.listCache.answer(r.store, "__mA")
					r.listCache.answer(r.store, "")
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	readers.Wait()
	cached, _ := r.listCache.answer(r.store, "__mA")
	if string(cached) != string(marshalKeysDoc(r.snapshotKeys("__mA"))) {
		t.Fatalf("the cached slice disagrees with the store")
	}
	cachedFull, _ := r.listCache.answer(r.store, "")
	if string(cachedFull) != string(marshalKeysDoc(r.snapshotKeys(""))) {
		t.Fatalf("the cached full queue disagrees with the store")
	}
	if got := len(r.snapshotKeys("__mA")["req"]); got != 120 {
		t.Fatalf("the store holds %d keys, want 120", got)
	}
}

func TestListCacheStatsKeysKept(t *testing.T) {
	// tests/test_relay_list_cache.py::test_stats_names_the_list_cache_and_keeps_every_key: the
	// keys /stats served before the cache existed, and the cache counters beside them.
	r := newTestRelay(t, nil)
	r.put("req", "j1__mA", []byte("x"))
	r.listCache.answer(r.store, "__mA")
	r.listCache.answer(r.store, "__mA")
	r.listCache.answer(r.store, "")
	doc := r.statsDoc()
	for _, k := range []string{
		"counters", "occupation", "legacy_entry_cap", "entries_max_per_kind", "budget_bytes_per_kind",
		"entry_overhead_bytes", "bytes", "fill", "fill_max", "alarm_threshold", "alarm", "retention_s",
		"prev_token_uses", "signature", "kit_floor", "rate_max", "rate_window_s", "tracked_ips", "uptime_s",
	} {
		if _, ok := doc.vals[k]; !ok {
			t.Fatalf("%s is missing from /stats", k)
		}
	}
	lc, ok := doc.vals["list_cache"].(*orderedMap)
	if !ok {
		t.Fatalf("list_cache is missing")
	}
	var buf strings.Builder
	lc.marshal(&buf)
	var parsed map[string]int64
	json.Unmarshal([]byte(buf.String()), &parsed)
	if parsed["hits"] != 1 || parsed["builds"] != 2 || parsed["entries"] != 2 {
		t.Fatalf("list_cache: %v", parsed)
	}
}
