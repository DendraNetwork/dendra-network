package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// A gateway reads the whole history of its signer once. The next day, and after a restart, its
// first job costs a few searches of one block, well inside the limit of one snapshot.
func TestSignerHistoryIsReadOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		began := time.Now().UTC()
		head := func() int64 { return 50000 + int64(time.Since(began)/(5*time.Second)) }
		const every, first = 40, int64(40) // One debit of 2 udndr every 40 blocks.
		var searches, wide atomic.Int64
		key := `{"@type":"/cosmos.crypto.secp256k1.PubKey","key":"fixture"}`
		index := fixtureTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("x-cosmos-block-height", r.Header.Get("x-cosmos-block-height"))
			switch {
			case strings.HasSuffix(r.URL.Path, "/blocks/latest"):
				fmt.Fprintf(w, `{"block":{"header":{"height":"%d","time":%q,"chain_id":"workload-test"}}}`, head(), time.Now().UTC().Format(time.RFC3339Nano))
			case strings.HasSuffix(r.URL.Path, "/account_info/"+signerAddress):
				fmt.Fprintf(w, `{"info":{"address":%q,"sequence":"%d","pub_key":%s}}`, signerAddress, head()/every, key)
			case strings.HasSuffix(r.URL.Path, "/txs"):
				searches.Add(1)
				var from, to int64
				query, signer := r.URL.Query().Get("query"), "coin_spent.spender='"+signerAddress+"' AND "
				if _, err := fmt.Sscanf(query, signer+"tx.height = %d", &from); err == nil {
					to = from
				} else if _, err := fmt.Sscanf(query, signer+"tx.height >= %d AND tx.height <= %d", &from, &to); err == nil {
					wide.Add(1)
				} else {
					t.Errorf("unbound history query %q", query)
				}
				rows, total := []string{}, 0
				for block := max(first, (from+every-1)/every*every); block <= to; block += every {
					if total++; total <= 100 {
						at := began.Add(time.Duration(block-50000) * 5 * time.Second)
						rows = append(rows, fmt.Sprintf(`{"txhash":"%064X","height":"%d","timestamp":%q,"code":0,"events":[{"type":"coin_spent","attributes":[{"key":"spender","value":%q},{"key":"amount","value":"2udndr"}]}],"tx":{"body":{},"auth_info":{"signer_infos":[{"public_key":%s,"sequence":"%d"}]}}}`, block, block, at.Format(time.RFC3339), signerAddress, key, block/every-1))
					}
				}
				fmt.Fprintf(w, `{"total":"%d","tx_responses":[%s]}`, total, strings.Join(rows, ","))
			default:
				http.NotFound(w, r)
			}
		}))
		open := func(home string) *chainClient {
			c := newChainClient(&config{homeDir: home, env: envReader(nil)}, t.Logf)
			c.chainIDv, c.stopping, c.http.Transport = "workload-test", t.Context(), index
			return c
		}
		snapshot := func(c *chainClient, limit int64) {
			t.Helper()
			searches.Store(0)
			wide.Store(0)
			h, err := c.budgetSnapshot(signerAddress, "")
			if err != nil || h.Total != h.Head/every*2 {
				t.Fatalf("total %d at %d: %v", h.Total, h.Head, err)
			}
			if n := searches.Load(); n > limit || limit < 40 && wide.Load() > 0 {
				t.Fatalf("%d searches, %d over the whole index, for a total at %d", n, wide.Load(), h.Head)
			}
		}
		home := t.TempDir()
		root := filepath.Join(home, "workload-receipts")
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		c := open(home)
		time.Sleep(24*time.Hour - time.Since(began) - 10*time.Second)
		snapshot(c, 1000)
		time.Sleep(20 * time.Second) // Past midnight.
		snapshot(c, 6)

		// A crash leaves the files as they are. The lock of the first process ends with it.
		next := t.TempDir()
		if err := os.CopyFS(next, os.DirFS(home)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		c = open(next)
		snapshot(c, 1+18)

		// A day later the total is compared with every receipt, while snapshots go on.
		time.Sleep(23 * time.Hour)
		snapshot(c, 100)
		time.Sleep(59 * time.Minute)
		snapshot(c, 100)
		searches.Store(0)
		time.Sleep(10 * time.Minute)
		if n := searches.Load(); n < 50000/every {
			t.Fatalf("the daily comparison read %d receipts of %d", n, 50000/every)
		}
		raw, err := os.ReadFile(filepath.Join(next, "workload-receipts", "history.jsonl"))
		var saved struct{ Checked time.Time }
		if line, _, _ := strings.Cut(string(raw), "\n"); err != nil || json.Unmarshal([]byte(line), &saved) != nil || time.Since(saved.Checked) > time.Hour {
			t.Fatalf("the file does not hold the comparison: %v %v", saved, err)
		}
	})
}
