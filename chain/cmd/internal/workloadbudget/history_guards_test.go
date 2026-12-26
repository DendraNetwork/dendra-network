package workloadbudget

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// comparedReader holds a total that is a day past its last comparison.
func comparedReader(t *testing.T) (*signerIndex, *Reader) {
	x := newSignerIndex(t, 30000, 40)
	reader := new(Reader)
	reader.pause = time.Microsecond
	x.mustRead(reader, "")
	x.advance(30000+blocksPerDay, 40)
	x.mustRead(reader, "")
	return x, reader
}

func TestHistoryComparisonAddsTheReceiptsUp(t *testing.T) {
	for name, damage := range map[string]func(p *historyPrefix){
		"total": func(p *historyPrefix) { p.total++ },
		"days": func(p *historyPrefix) {
			p.days["2026-12-01"], p.days["2026-12-02"] = p.days["2026-12-01"]+2, p.days["2026-12-02"]-2
		},
	} {
		t.Run(name, func(t *testing.T) {
			x, reader := comparedReader(t)
			damage(&reader.prefix)
			lineage := reader.lineage
			if err := reader.Check(t.Context(), x.get); err == nil || !strings.Contains(err.Error(), "differs from its receipts") {
				t.Fatalf("a total its receipts do not give was accepted: %v", err)
			}
			if reader.lineage == lineage {
				t.Fatal("the wrong total was kept")
			}
		})
	}
}

func TestHistoryComparisonOnANodeBehind(t *testing.T) {
	x, reader := comparedReader(t)
	lineage, checked := reader.lineage, reader.prefix.checked
	behind := &signerIndex{t: t, head: 29000, blocks: x.blocks[:725]}
	if err := reader.Check(t.Context(), behind.get); err == nil || !strings.Contains(err.Error(), "behind the signer total") {
		t.Fatalf("compared with a node behind the total: %v", err)
	}
	if reader.lineage != lineage || !reader.prefix.checked.Equal(checked) {
		t.Fatal("a node behind changed the total or its date")
	}
}

// A comparison that ends after its total was dropped says nothing about the total that replaced it.
func TestHistoryComparisonOfADroppedTotal(t *testing.T) {
	for name, debits := range map[string]map[int]int64{"equal": nil, "different": {17: 4}} {
		t.Run(name, func(t *testing.T) {
			x, reader := comparedReader(t)
			checked, dropped := reader.prefix.checked, reader.lineage+1
			x.debits = debits
			replaced := false
			get := func(ctx context.Context, path string, height int64, out any) error {
				if !replaced && strings.Contains(path, "/txs?") {
					replaced = true
					reader.mu.Lock()
					reader.lineage = dropped
					reader.mu.Unlock()
				}
				return x.get(ctx, path, height, out)
			}
			err := reader.Check(t.Context(), get)
			if (err != nil) != (debits != nil) || !replaced {
				t.Fatalf("comparison: %v", err)
			}
			if reader.lineage != dropped || len(reader.prefix.entries) == 0 {
				t.Fatal("an old comparison dropped the new total")
			}
			if !reader.prefix.checked.Equal(checked) {
				t.Fatal("an old comparison dated the new total")
			}
		})
	}
}

func TestHistoryRefusesAnotherDayAndALaterReceipt(t *testing.T) {
	x := newSignerIndex(t, 30000, 40)
	read := func(head int64, day string) error {
		get := func(ctx context.Context, path string, height int64, out any) error {
			if strings.HasSuffix(path, "/blocks/latest") {
				return json.Unmarshal(fmt.Appendf(nil, `{"block":{"header":{"time":%q,"height":"30000","chain_id":"fixture"}}}`, blockTime(head).Format(time.RFC3339)), out)
			}
			return x.get(ctx, path, height, out)
		}
		_, err := new(Reader).Read(t.Context(), get, "owner", "fixture", day, "")
		return err
	}
	if err := read(30000, "2026-12-02"); err != nil {
		t.Fatal(err)
	}
	if err := read(30000, "2026-12-01"); err == nil || !strings.Contains(err.Error(), "current UTC day") {
		t.Errorf("read under another day: %v", err)
	}
	// The head is dated before its own last receipts, on the same day.
	if err := read(29000, "2026-12-02"); err == nil || !strings.Contains(err.Error(), "outside account snapshot") {
		t.Errorf("a receipt later than the head was counted: %v", err)
	}
}

func TestHistoryRefusesASecondOpeningOfAJob(t *testing.T) {
	var h History
	if err := h.recordOpening("job-1", Opening{Fee: 1}); err != nil {
		t.Fatal(err)
	}
	if err := h.recordOpening("job-1", Opening{Fee: 5}); err == nil || h.OpenFees["job-1"] != 1 {
		t.Fatalf("a job opened twice was accepted: fee %d", h.OpenFees["job-1"])
	}
}
