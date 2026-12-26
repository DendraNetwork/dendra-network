package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The generator that main opens reads its whole history once, then only its end, after midnight
// and after a restart too, and compares it with the complete one a day later.
func TestWorkloadHistoryIsReadOnce(t *testing.T) {
	genesis := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	const day, every = 17280, 200 // Blocks of five seconds, one debit of 2 udndr every 200.
	var head, searches, wide atomic.Int64
	transport := roundTrip(func(r *http.Request) (*http.Response, error) {
		out := httptest.NewRecorder()
		out.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
		now := head.Load()
		key := fmt.Sprintf(`{"@type":%q,"key":%q}`, fixtureKey["@type"], fixtureKey["key"])
		at := func(block int64) string {
			return genesis.Add(time.Duration(block) * 5 * time.Second).Format(time.RFC3339)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
			fmt.Fprintf(out, `{"block":{"header":{"height":"%d","time":%q,"chain_id":"fixture"}}}`, now, at(now))
		case strings.Contains(r.URL.Path, "/account_info/"):
			fmt.Fprintf(out, `{"info":{"address":%q,"sequence":"%d","pub_key":%s}}`, testAddress, now/every, key)
		case strings.HasSuffix(r.URL.Path, "/txs"):
			searches.Add(1)
			first, last := searchedBlocks(t, r)
			if first != last {
				wide.Add(1)
			}
			rows, total := []string{}, 0
			for block := max(every, (first+every-1)/every*every); block <= last; block += every {
				if total++; total <= 100 {
					rows = append(rows, fmt.Sprintf(`{"txhash":"%064X","height":"%d","timestamp":%q,"code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"2udndr"}]}],"tx":{"body":{},"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"%d"}]}}}`, block, block, at(block), testAddress, key, block/every-1))
				}
			}
			fmt.Fprintf(out, `{"total":"%d","tx_responses":[%s]}`, total, strings.Join(rows, ","))
		default:
			t.Errorf("unexpected request %s", r.URL)
		}
		return out.Result(), nil
	})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	compared := make(chan string, 1)
	logf := func(format string, args ...any) {
		if strings.Contains(format, "matches the complete history") {
			compared <- fmt.Sprintf(format, args...)
		}
	}
	open := func(dir string) *workload {
		w := openWorkload(config{address: testAddress, network: "fixture", rest: "http://chain.invalid", dataDir: dir}, logf)
		w.http = &http.Client{Transport: transport}
		return w
	}
	read := func(w *workload, limit int64) {
		t.Helper()
		searches.Store(0)
		wide.Store(0)
		now := head.Load()
		h, err := w.debits(ctx, genesis.Add(time.Duration(now)*5*time.Second).Format(time.DateOnly), "")
		if err != nil || h.total != now/every*2 {
			t.Fatalf("total %d at %d: %v", h.total, now, err)
		}
		if n := searches.Load(); n > limit || limit < 40 && wide.Load() > 0 {
			t.Fatalf("%d searches, %d over the whole index, at %d", n, wide.Load(), now)
		}
	}
	head.Store(3*day - 2)
	dir := t.TempDir()
	w := open(dir)
	read(w, 100)
	head.Store(3*day + 2)
	read(w, 5)

	next := t.TempDir() // As a crash leaves the files, without the lock of the first process.
	if err := os.CopyFS(next, os.DirFS(dir)); err != nil {
		t.Fatal(err)
	}
	head.Add(20)
	w = open(next)
	read(w, 1+24)

	head.Store(4*day + 100)
	read(w, 100)
	select {
	case line := <-compared:
		if n := searches.Load(); n < head.Load()/every {
			t.Fatalf("%q after %d searches", line, n)
		}
	case <-time.After(time.Minute):
		t.Fatal("the total was not compared with the complete history")
	}
}
