package workmodel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
)

func TestFirstFreeReadingToday(t *testing.T) {
	const card = "GPU-11111111-2222-3333-4444-555555555555 24576 "
	for _, first := range []bool{true, false} {
		dir := t.TempDir()
		now := time.Unix(20000*86400, 0)
		d, err := UpdateBudget(dir, strings.NewReader(card+"?"), first, now, "")
		if err != nil || d.State != "unknown" || d.Model != "" || !strings.Contains(d.Notice(), "nvidia-smi") {
			t.Errorf("first=%t, missing reading: %+v %v", first, d, err)
		}
		b, _, choice, ok := readBudget(dir)
		if !ok || b.Confirmed.At != 0 || choice != "unread" {
			t.Errorf("unverified pull %q, budget %+v", choice, b)
		}
		d, err = UpdateBudget(dir, strings.NewReader(card+"11000"), false, now.Add(time.Hour), "")
		if err != nil || d.Model != "text-12gb" {
			t.Errorf("same day: %+v %v", d, err)
		}
	}
}

func TestOldUnmeasuredReceipt(t *testing.T) {
	const card = "GPU-11111111-2222-3333-4444-555555555555"
	dir := t.TempDir()
	now := time.Unix(20000*86400, 0)
	old := sample{At: now.Unix(), Available: -1}
	b := budget{Cards: cardSet(map[string]bool{hw.Fingerprint(card): true}, ""), Total: 24576, Last: old, Confirmed: old}
	data, _ := json.Marshal(b)
	if err := os.WriteFile(filepath.Join(dir, "work-memory-a.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, pullFile), []byte("text-24gb\na "+digest(data)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for i, free := range []string{"?", "7000"} {
		d, err := UpdateBudget(dir, strings.NewReader(card+" 24576 "+free), false, now.Add(time.Duration(i)*time.Minute), "")
		if err != nil || i == 0 && (d.State != "unknown" || d.Model != "") || i == 1 && d.Model != "text-8gb" {
			t.Fatalf("reading %s: %+v %v", free, d, err)
		}
	}
}
