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
	"time"
)

const deliveryHash = "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"

func callCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return len(strings.Fields(string(data)))
}

// An unlisted commitment from 2001 must produce no more chain traffic, even after restart.
func TestDeliveryExpiresUnlistedCommit(t *testing.T) {
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list" {
			fmt.Fprint(w, `{"req":[],"res":[]}`)
			return
		}
		w.WriteHeader(404)
	})
	old := "job1000000000000__m1"
	if err := m.writeJournal(object{old: object{"commit": deliveryHash, "deposited": true}}); err != nil {
		t.Fatal(err)
	}
	m.chain.ChainID = "dendra-testnet"
	dir := t.TempDir()
	tx, q := filepath.Join(dir, "tx"), filepath.Join(dir, "q")
	fakeCLI(t, `case "$*" in *"tx jobs create-commit"*) echo a >> "`+tx+`"; echo '{"code":18,"raw_log":"index already set","txhash":"`+deliveryHash+`"}';; *"query jobs get-commit"*) echo q >> "`+q+`"; echo '{"commit":{"result_commit":"ffff"}}';; *) exit 1;; esac`)
	m.writeFailures(object{old: object{"kind": "anchor", "why": "commit refused (code 18)", "last_at": 1, "next_at": 0}})
	const rounds = 40
	for i := 0; i < rounds; i++ {
		if err := m.pass(); err != nil {
			t.Fatal(err)
		}
		if i == rounds/2 {
			m = &miner{id: m.id, dir: m.dir, relay: m.relay, chain: m.chain, engine: m.engine, epochAt: time.Now(), done: map[string]bool{}}
		}
		f := m.failures()
		if obj(f[old]) == nil {
			t.Fatal("expiry lost the first refusal")
		}
		obj(f[old])["next_at"] = 0
		m.writeFailures(f)
	}
	broadcasts, queries := callCount(t, tx), callCount(t, q)
	if err := m.pass(); err != nil {
		t.Fatal(err)
	}
	q0, t0 := callCount(t, q), callCount(t, tx)
	for i := 0; i < 10; i++ {
		if err := m.pass(); err != nil {
			t.Fatal(err)
		}
	}
	j, _ := m.journal()
	f := obj(m.failures()[old])
	t.Logf("Delivery due_passes=%d broadcasts=%d queries=%d backoff_passes=10 backoff_queries=%d backoff_broadcasts=%d journal_kept=%v abandoned=%v counted=%v why=%v",
		rounds, broadcasts, queries, callCount(t, q)-q0, callCount(t, tx)-t0, j[old] != nil, f["abandoned"], f["counted"], f["why"])
	if callCount(t, tx) != 0 || callCount(t, q) != 0 || j[old] != nil || f["abandoned"] != true {
		t.Fatalf("expired commitment replayed or retained: broadcasts=%d queries=%d journal=%v abandoned=%v", callCount(t, tx), callCount(t, q), j[old] != nil, f["abandoned"])
	}
	if first := obj(f["first_failure"]); text(first["why"]) != "commit refused (code 18)" || text(first["kind"]) != "anchor" {
		t.Fatalf("expiry lost the first refusal: %v", first)
	}
}

// A leftover failure record cannot vouch for a newly computed response.
func TestDeliveryRequiresDepositBeforeCommit(t *testing.T) {
	for _, staleAnchor := range []bool{false, true} {
		t.Run(fmt.Sprint("stale_anchor_", staleAnchor), func(t *testing.T) {
			sk, envelope := sealedDelivery(t)
			var posts atomic.Int32
			m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/list":
					deliveryList(w)
				case r.URL.Path == "/req/"+deliveryKey:
					json.NewEncoder(w).Encode(envelope)
				case strings.HasPrefix(r.URL.Path, "/res/"):
					posts.Add(1)
					w.WriteHeader(200)
				default:
					w.WriteHeader(404)
				}
			})
			m.sk = sk
			base := commitAnswerFlags
			t.Cleanup(func() { commitAnswerFlags = base })
			commitAnswerFlags = func(h string) []string { return []string{"--answer-hash", h} }
			if staleAnchor {
				m.writeFailures(object{deliveryKey: object{"kind": "anchor", "why": "commit inclusion not confirmed", "last_at": 1, "next_at": 0, "failures": 1, "counted": 0}})
			}
			m.chain.ChainID = "dendra-testnet"
			tx := filepath.Join(t.TempDir(), "tx")
			fakeCLI(t, `case "$*" in *"tx jobs create-commit"*) echo a >> "`+tx+`"; echo '{"code":0,"txhash":"`+deliveryHash+`"}';; *"query tx "*) echo '{"height":"1","code":0,"txhash":"`+deliveryHash+`"}';; *) exit 1;; esac`)
			if err := m.pass(); err != nil {
				t.Fatal(err)
			}
			f := obj(m.failures()[deliveryKey])
			if posts.Load() != 0 || callCount(t, tx) != 0 || f["kind"] != "deposit" {
				t.Fatalf("commit without deposit: broadcasts=%d stage=%v", callCount(t, tx), f["kind"])
			}
			t.Logf("Delivery stale_anchor=%v deposits_posted=%d commit_broadcasts=%d stage=%v why=%v", staleAnchor, posts.Load(), callCount(t, tx), f["kind"], f["why"])
		})
	}
}

func TestDeliveryDepositRetention(t *testing.T) {
	t.Setenv("DENDRA_RELAY_RETENTION", "")
	m := deliveryMiner(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/list" {
			fmt.Fprint(w, `{"req":[],"res":[]}`)
			return
		}
		t.Errorf("unexpected relay request: %s", r.URL.Path)
		w.WriteHeader(404)
	})
	for _, tc := range []struct {
		name    string
		age     time.Duration
		expired bool
	}{
		{"restart in retention", 7*24*time.Hour - time.Minute, false},
		{"past retention", 7*24*time.Hour + time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := object{"ts": time.Now().Add(-tc.age).Unix(), "commit": deliveryHash, "sealed": object{"nonce": "aa", "ct": "bb"}}
			if err := m.writeJournal(object{deliveryKey: entry}); err != nil {
				t.Fatal(err)
			}
			m.writeFailures(object{})
			if err := m.pass(); err != nil {
				t.Fatal(err)
			}
			j, err := m.journal()
			f := obj(m.failures()[deliveryKey])
			if err != nil || (j[deliveryKey] == nil) != tc.expired || (f["abandoned"] == true) != tc.expired || (!tc.expired && f["kind"] != "deposit") {
				t.Fatalf("wrong deposit retention: journal=%v kind=%v abandoned=%v err=%v", j[deliveryKey] != nil, f["kind"], f["abandoned"], err)
			}
		})
	}
}

func TestDeliveryRepeatedRefusalPreservesNewerDiagnostic(t *testing.T) {
	m := miner{dir: t.TempDir()}
	var last object
	m.failureNote = func(f object) { last = f }
	fails := object{}
	m.fail(fails, "old", "anchor", "commit refused (code 18)", false, nil)
	m.fail(fails, "new", "fetch", "relay returned HTTP 503", false, nil)
	m.fail(m.failures(), "old", "anchor", "commit refused (code 18)", false, nil)
	if last["job"] != "new" {
		t.Fatalf("repeated refusal replaced newer diagnostic: %v", last)
	}
	f := obj(m.failures()["old"])
	attempts, _ := pythonInt(f["failures"])
	if attempts != 2 || obj(f["first_failure"])["why"] != "commit refused (code 18)" {
		t.Fatalf("retry history lost: %v", f)
	}
}

func TestDeliveryLegacyRetentionSurvivesRestart(t *testing.T) {
	t.Setenv("DENDRA_RELAY_RETENTION", "691200") // Eight days.
	m := miner{id: "m1", dir: t.TempDir()}
	j := object{deliveryKey: object{"commit": deliveryHash}}
	start := time.Now()
	for _, elapsed := range []time.Duration{0, 7*24*time.Hour + time.Minute, 8*24*time.Hour + time.Second} {
		expired, err := m.expireDelivery(deliveryKey, obj(j[deliveryKey]), j, m.failures(), start.Add(elapsed))
		if err != nil || expired != (elapsed > 8*24*time.Hour) {
			t.Fatalf("legacy delivery at %v: expired=%v err=%v", elapsed, expired, err)
		}
		j, err = m.journal()
		if err != nil {
			t.Fatal(err)
		}
		if !expired {
			ts, _ := uintValue(obj(j[deliveryKey])["ts"])
			if int64(ts) != start.Unix() {
				t.Fatalf("legacy retry window moved: timestamp=%d", ts)
			}
		}
	}
}

func TestDeliveryKeepsJournalIfExpiryCannotBeRecorded(t *testing.T) {
	m := miner{id: "m1", dir: t.TempDir()}
	j := object{deliveryKey: object{"ts": 1, "commit": deliveryHash}}
	if err := m.writeJournal(j); err != nil {
		t.Fatal(err)
	}
	fails := m.failures()
	if err := os.Mkdir(filepath.Join(m.dir, failuresName), 0700); err != nil {
		t.Fatal(err)
	}
	_, err := m.expireDelivery(deliveryKey, obj(j[deliveryKey]), j, fails, time.Now())
	saved, readErr := m.journal()
	if err == nil || readErr != nil || saved[deliveryKey] == nil {
		t.Fatalf("expiry discarded pending answer before saving refusal: %v, %v", err, readErr)
	}
}
