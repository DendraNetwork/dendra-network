package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettlementPrunesExpiredInvalidFees(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-time.Hour).Format(time.RFC3339Nano)
	path := filepath.Join(t.TempDir(), "settlement-budget.json")
	for _, fee := range []string{"0", "2501", "-1", `"bad"`} {
		data := fmt.Sprintf(`[{"at":%q,"fee":%s}]`, at, fee)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		live, err := reserveSettlementFee(path, now, 300)
		if err != nil || len(live) != 0 {
			t.Fatalf("expired fee %s: %v, %v", fee, live, err)
		}
		saved, err := os.ReadFile(path)
		want := fmt.Sprintf(`[{"at":%q,"fee":300}]`, now.Format(time.RFC3339Nano))
		if err != nil || string(saved) != want {
			t.Fatalf("saved %s, want %s: %v", saved, want, err)
		}
	}
}

func TestSettlementBudgetDiagnostics(t *testing.T) {
	now := time.Now().UTC()
	date := now.Format(time.RFC3339Nano)
	future := now.Add(time.Minute + time.Second).Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name, data string
		fee        uint64
		want       []string
	}{
		{"unreadable", "null", 300, []string{"array", "restore"}},
		{"invalid fee", fmt.Sprintf(`[{"at":%q,"fee":2501}]`, date), 300, []string{"2501", "2500", "restore"}},
		{"missing time", `[{"fee":300}]`, 300, []string{"timestamp", "restore"}},
		{"future entry", fmt.Sprintf(`[{"at":%q,"fee":300}]`, future), 300, []string{future, now.Add(time.Minute).Format(time.RFC3339Nano), "clock"}},
		{"request over cap", "[]", 2501, []string{"2501", "2500", "check"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settlement-budget.json")
			if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := reserveSettlementFee(path, now, tc.fee)
			for _, part := range append(tc.want, path) {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("want %q in %v", part, err)
				}
			}
			b, err := os.ReadFile(path)
			if err != nil || string(b) != tc.data {
				t.Fatalf("invalid budget changed: %q, %v", b, err)
			}
		})
	}
}

func TestSettlementBudgetReportsWhenTheFeeFits(t *testing.T) {
	now := time.Now().UTC()
	early, later := now.Add(-40*time.Minute), now.Add(-20*time.Minute)
	path := filepath.Join(t.TempDir(), "settlement-budget.json")
	entries := []settlementSpend{{later, 2000}, {now, 2500}, {early, 300}, {now, 2500}, {now, 2500}}
	if err := saveSettlementBudget(path, entries); err != nil {
		t.Fatal(err)
	}
	_, err := reserveSettlementFee(path, now, 1500)
	for _, part := range []string{path, "9800", "1500", "10000", later.Add(time.Hour).Format(time.RFC3339Nano)} {
		if err == nil || !strings.Contains(err.Error(), part) {
			t.Errorf("want %q in %v", part, err)
		}
	}
	if _, err := reserveSettlementFee(path, later.Add(time.Hour), 1500); err != nil {
		t.Fatal(err)
	}
}

func TestSettlementDatesLegacyMarkers(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, delta := range []time.Duration{time.Minute, time.Minute + time.Second} {
		t.Run(delta.String(), func(t *testing.T) {
			dir := t.TempDir()
			marker := settlementMarker(dir, "dendra", "m1", "old")
			if err := claimSettlement(marker); err != nil {
				t.Fatal(err)
			}
			at := now.Add(delta)
			if err := os.Chtimes(marker, at, at); err != nil {
				t.Fatal(err)
			}
			_, err := reserveSettlementFee(filepath.Join(dir, "settlement-budget.json"), now, 300)
			want := []string{marker, at.Format(time.RFC3339Nano)}
			if delta > time.Minute {
				want = append(want, "clock", now.Add(time.Minute).Format(time.RFC3339Nano))
			} else {
				want = append(want, "wait", at.Add(time.Hour).Format(time.RFC3339Nano))
			}
			for _, part := range want {
				if err == nil || !strings.Contains(err.Error(), part) {
					t.Errorf("want %q in %v", part, err)
				}
			}
		})
	}
}
