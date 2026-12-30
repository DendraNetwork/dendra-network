package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHostStatusReadings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ blocks, registration, drain, kit string }{
		{`{}`, "pending", "unread", "null "},
		{`{"registration":{"unread":"not published yet"},"presence":{"draining":"yes"}}`, "pending", "unread", "null "},
		{`{"registration":{"state":"registered"},"identity":{"identity_mismatch":{"operator":"other"}},"presence":{"draining":false}}`, "mismatch", "pending", "null "},
		{`{"registration":{"state":"registered"},"identity":{"identity_mismatch":{"operator":""}},"presence":{"draining":true}}`, "registered", "confirmed", "null "},
		{`{"registration":{"state":"refused"},"kit":{"status":{"kit_behind":false,"kit_latest":3}}}`, "refused", "unread", "false 3"},
		{`{"registration":{"state":"deferred","reason":"ip_quota"},"kit":{"status":{"kit_behind":true,"kit_latest":"v1.2/3 -_"}}}`, "deferred:ip_quota", "unread", "true v1.23-_"},
		{`{"registration":{"state":"deferred","reason":7},"kit":{"status":{"kit_behind":"true"}}}`, "deferred:7", "unread", "null "},
		{`{"registration":{"state":"deferred"},"kit":{"status":{"kit_latest":"abcdefghijklmnopqrstuvwxyz1234567890"}}}`, "deferred:unknown", "unread", "null abcdefghijklmnopqrstuvwxyz123456"},
		{`{"registration":{"state":"thinking"}}`, "unread", "unread", "null "},
		{`{"registration":"registered"}`, "unread", "unread", "null "},
	} {
		write(fmt.Sprintf(`{"schema":1,"written_at":%q,"blocks":%s}`, time.Now().UTC().Format(time.RFC3339), tc.blocks))
		d := readDocument(path, true)
		if d == nil || registrationWord(d) != tc.registration || drainWord(d) != tc.drain || kitLine(d) != tc.kit {
			t.Errorf("%s gave %q %q %q, want %q %q %q", tc.blocks, registrationWord(d), drainWord(d), kitLine(d), tc.registration, tc.drain, tc.kit)
		}
	}
	write(`{"schema":1,"written_at":"2000-01-01T00:00:00Z","blocks":{"registration":{"state":"registered"},"presence":{"draining":true},"kit":{"status":{"kit_behind":true}}}}`)
	if d := readDocument(path, true); registrationWord(d) != "unread" || drainWord(d) != "unread" || kitLine(readDocument(path, false)) != "true " {
		t.Fatal("stale status must keep only the kit reading")
	}
	write("broken")
	if readDocument(path, false) != nil {
		t.Fatal("accepted a broken status document")
	}
}

func TestJudgeLedgerReading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "judge.json")
	for _, tc := range []struct {
		state, since string
		code         int
	}{
		{"", "", 3}, {"broken", "", 3}, {"[]", "", 3}, {"{}", "", 0}, {`{"counters":[]}`, "", 0}, {`{"counters":{}}`, "", 0},
		{`{"counters":{"since":12345678901234567890,"abstentions":{"memory-guard":2},"last_load":{"load_s":3.5},"extra":"private"}}`, "12345678901234567890", 0},
	} {
		if tc.state != "" {
			if err := os.WriteFile(path, []byte(tc.state), 0600); err != nil {
				t.Fatal(err)
			}
		}
		line, code := judgeLedgerLine(path)
		d, err := parse(line)
		if err != nil || code != tc.code || len(d) != 3 {
			t.Fatalf("%q gave %s (%d, %v), want three fields and exit %d", tc.state, line, code, err, tc.code)
		}
		if tc.since == "" {
			for _, k := range []string{"since", "last_load", "abstentions"} {
				if v, ok := d[k]; !ok || v != nil {
					t.Errorf("%s has %s = %v, want null", line, k, v)
				}
			}
		} else if fmt.Sprint(d["since"]) != tc.since || fmt.Sprint(obj(d["last_load"])["load_s"]) != "3.5" || fmt.Sprint(obj(d["abstentions"])["memory-guard"]) != "2" {
			t.Errorf("ledger %s lost counters from %s", line, tc.state)
		}
	}
}
