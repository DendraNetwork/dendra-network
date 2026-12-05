package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAuditDamagedReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "miner-health.last.json")
	errors := map[string]int64{}
	for _, tail := range []string{"", "]", "}"} {
		if err := os.WriteFile(path, []byte(`{"slot":7,"rc":0}`+tail), 0600); err != nil {
			t.Fatal(err)
		}
		rows := gather([]string{path}, errors, t.Logf)
		if tail == "" {
			if len(rows) != 1 || !rows[0].up || rows[0].slot != 7 {
				t.Fatal("valid report lost")
			}
		} else if len(rows) != 0 || errors[path] == 0 {
			t.Fatalf("invalid JSON ending %q: rows=%d read errors=%d", tail, len(rows), errors[path])
		}
	}
}

func TestAuditSlotIdentity(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.json")
	kit := filepath.Join(dir, "kit.json")
	if err := os.WriteFile(kit, []byte(`{"slot":0,"rc":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{`"unread"`, "null", "-1", "3.5", "3.00000000000000001", "1000"} {
		if err := os.WriteFile(first, []byte(`{"schema":1,"tool":"miner_health","slot":`+value+`,"rc":0}`), 0600); err != nil {
			t.Fatal(err)
		}
		failures := map[string]int64{}
		rows := gather([]string{first, kit}, failures, t.Logf)
		if len(rows) != 1 || rows[0].slot != 0 || rows[0].rc == nil || *rows[0].rc != 2 || failures[first] != 1 {
			t.Fatalf("invalid slot %s displaced or accompanied the kit report, read errors=%d", value, failures[first])
		}
	}
	rows, err := parseFile([]byte(`{"rc":0}`))
	if err != nil || len(rows) != 1 || rows[0].slot != 0 {
		t.Fatal("legacy report without a slot lost its default")
	}
}

func TestWholeSlotWrittenAsDecimal(t *testing.T) {
	for _, value := range []string{"1.0", "10e-1"} {
		rows, err := parseFile([]byte(`{"schema":1,"slot":` + value + `}`))
		if err != nil || len(rows) != 1 || rows[0].slot != 1 {
			t.Fatal("lost a whole slot number", value, err)
		}
	}
}
