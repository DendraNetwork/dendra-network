package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The Python gateway wrote this digest for 192.0.2.17 with 32 'a' bytes as its salt.
const pythonClient = "ip-3e6560a59c8c886ea595505f4873336b"

func TestAuditClassicBudgetTransition(t *testing.T) {
	for _, tc := range []struct {
		name, open string
		tagged     bool
	}{
		{"python", "{}", false}, {"python reservation", `{"` + pythonClient + `":10}`, false},
		{"tagged classic", "{}", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_TOK_IP": "10", "DENDRA_FREE_TOK_DAY": "100", "DENDRA_OUT_ALLOW": "1"})
			g.cfg.ipSalt = bytes.Repeat([]byte{'a'}, 32)
			g.quota.salt = g.cfg.ipSalt
			at := time.Date(2026, 12, 2, 23, 59, 59, 0, time.UTC)
			tag := ""
			if tc.tagged {
				tag = fmt.Sprintf(`"key_id":%q,`, g.quota.keyID())
			}
			raw := fmt.Sprintf(`{%s"day":"2026-12-02","glob":10,"ip":{%q:10},"open":%s}`, tag, pythonClient, tc.open)
			if err := os.WriteFile(g.cfg.quotaFile, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			bucket, _ := addressBucket("192.0.2.17")
			stub.balance = 0
			check := func(want string) {
				t.Helper()
				_, out := g.runFree(nil, "text-8gb", g.quota.privateKey(bucket), "tok:fixture", 1)
				if out.fail == nil || out.fail.code != want || stub.calls != 0 {
					t.Fatalf("first refusal = %+v, want %s before any job (jobs=%d)", out.fail, want, stub.calls)
				}
			}
			for i := 0; i < 2; i++ {
				g = newGateway(g.cfg, t.Logf)
				g.jobs, g.gwAddr = stub, stubGatewayAddr
				g.quota.now = func() time.Time { return at }
				if err := g.quota.load(); err != nil {
					t.Fatal(err)
				}
				check("quota_exhausted")
				reopens := "2026-12-04T00:00:00Z"
				if tc.tagged {
					reopens = "2026-12-03T00:00:00Z"
				}
				if status := g.freeStatus(); status["open"] != false || status["reason"] != "quota_exhausted" || status["reopens_at"] != reopens {
					t.Fatalf("public status did not report the quota hold: %v", status)
				}
			}
			at = at.Add(time.Second)
			if !tc.tagged {
				check("quota_exhausted")
				at = at.AddDate(0, 0, 1)
			}
			check("free_budget_empty")
		})
	}
}

func TestAuditUnverifiedQuotaSalt(t *testing.T) {
	at := time.Date(2026, 12, 2, 23, 59, 59, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "quota.json")
	original := []byte(fmt.Sprintf(`{"day":"2026-12-02","glob":10,"ip":{%q:10},"open":{}}`, pythonClient))
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	open := func(salt byte) *quotaState {
		q := newQuotaState(path, 100, 10, t.Logf)
		q.now = func() time.Time { return at }
		q.salt = bytes.Repeat([]byte{salt}, 32)
		return q
	}
	for _, salt := range []byte{'b', 'a'} {
		q := open(salt)
		if err := q.load(); err != nil {
			t.Fatal(err)
		}
		if ok, _ := q.reserve(q.privateKey("192.0.2.17"), 1); ok {
			t.Error("unverified salt authorized another token")
		}
		if q.issue([]string{"b:fixture"}, []int64{10}) {
			t.Error("unverified salt allowed an issuance to rewrite the checkpoint")
		}
		raw, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(raw, original) {
			t.Fatal("unverified salt changed the original checkpoint", err)
		}
		if _, err := q.readDoc(); err == nil {
			t.Fatal("offline migration reported success for an unverified salt")
		}
	}
	q := open('b')
	if err := q.load(); err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Second).AddDate(0, 0, 1)
	key := q.privateKey("192.0.2.17")
	if ok, _ := q.reserve(key, 1); !ok {
		t.Fatal("new UTC day stayed closed")
	}
	q = open('b')
	if err := q.load(); err != nil || q.ip[key] != 1 {
		t.Fatal("new day's reservation was lost", err)
	}
	if err := open('a').load(); err == nil {
		t.Fatal("new day's tagged quota accepted the old key")
	}
	// An offline import first attempted after the last overlapping UTC day binds only fresh counters.
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	doc, err := q.readDoc()
	if err != nil || doc.KeyID != q.keyID() || *doc.Day != q.today() || *doc.Glob != 0 || len(doc.IP) != 0 {
		t.Fatal("offline rollover failed to retire the unverified counters", doc, err)
	}
}

// At 02:30 UTC on December 2 the Python writer in UTC-10 still records December 1.
func TestAuditLegacyCivilDay(t *testing.T) {
	const day = "2026-12-01"
	start := time.Date(2026, 12, 2, 2, 31, 0, 0, time.UTC)
	safe := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, counters string
		wantSpent      int64
	}{
		{"python", fmt.Sprintf(`"glob":10,"ip":{%q:10},"open":{}`, pythonClient), 0},
		{"global only", `"glob":10,"ip":{}`, 0},
		{"legacy open address", `"glob":0,"ip":{},"open":{"192.0.2.17":10}`, 0},
		{"with ledger", fmt.Sprintf(`"glob":10,"ip":{%q:10},"spent_udndr":3,"inflight":{"job":{"day":"2026-12-03","udndr":7}}`, pythonClient), 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, stub := freeGateway(t, map[string]string{"DENDRA_FREE_TOK_IP": "10", "DENDRA_FREE_TOK_DAY": "100", "DENDRA_OUT_ALLOW": "1"})
			at := start
			original := []byte(fmt.Sprintf(`{"day":%q,%s}`, day, tc.counters))
			path := g.cfg.quotaFile
			putOriginal := func() {
				t.Helper()
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			}
			putOriginal()
			for _, salt := range []byte{'a', 'b'} {
				g.cfg.ipSalt = bytes.Repeat([]byte{salt}, 32)
				g = newGateway(g.cfg, t.Logf)
				g.quota.now = func() time.Time { return at }
				g.jobs, g.gwAddr = stub, stubGatewayAddr
				stub.balance = 0
				at = start
				if _, err := g.quota.readDoc(); err == nil {
					t.Fatal("offline migration erased an overlapping civil day")
				}
				if err := g.quota.load(); err != nil {
					t.Fatal(err)
				}
				for _, now := range []time.Time{start, safe.Add(-time.Nanosecond)} {
					at = now
					_, out := g.runFree(nil, "text-8gb", "fixture", "tok:fixture", 1)
					if out.fail == nil || out.fail.code != "quota_exhausted" || stub.calls != 0 {
						t.Fatalf("civil day reopened early: refusal=%v jobs=%d", out.fail, stub.calls)
					}
					if allowed, _ := g.quota.reserve("fixture", 1); allowed || g.quota.issue([]string{"b:fixture"}, []int64{10}) {
						t.Fatal("unverified quota allowed a reservation or issuance")
					}
					if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
						t.Fatal("original checkpoint changed during hold", err)
					}
				}
			}
			at = safe
			if ok, why := g.quota.reserve("fixture", 1); !ok {
				t.Fatalf("safe UTC day stayed closed: %s", why)
			}
			if g.quota.spent != tc.wantSpent {
				t.Fatalf("in-memory rollover charged %d, want %d", g.quota.spent, tc.wantSpent)
			}
			putOriginal()
			doc, err := g.quota.readDoc()
			if err != nil || *doc.Day != safe.Format(time.DateOnly) || doc.KeyID != g.quota.keyID() || *doc.Glob != 0 || len(doc.IP)+len(doc.Open) != 0 || doc.Inflight["job"].Udndr != tc.wantSpent {
				t.Fatalf("offline migration lost the fresh day or its reservation: %+v, %v", doc, err)
			}
			for i := 0; i < 2; i++ {
				if err := g.quota.load(); err != nil || g.quota.spent != tc.wantSpent {
					t.Fatal("restart changed the charge", g.quota.spent, err)
				}
			}
		})
	}
}
