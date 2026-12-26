package workmodel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
)

func TestKitThresholds(t *testing.T) {
	b, err := os.ReadFile("../../../../../deploy/mainnet-miner/hardware-policy.sh")
	if err != nil {
		t.Fatal(err)
	}
	_, table, ok := strings.Cut(string(b), "<<'MODELS'\n")
	table, _, _ = strings.Cut(table, "\nMODELS")
	var rows []string
	for _, c := range classes {
		rows = append(rows, fmt.Sprintf("%d %s", c.mb, c.id))
		if modelFor(c.mb) != c.id || modelFor(c.mb-1) == c.id {
			t.Fatal(c)
		}
	}
	if !ok || strings.Join(rows, "\n") != table {
		t.Fatal(rows, table)
	}
	// The kit leaves a card alone under the free memory that the smallest model needs.
	if need := fmt.Sprintf("kit_smallest_need_mb(){ printf '%d\\n'; }", classes[len(classes)-1].need); !strings.Contains(string(b), need) {
		t.Fatal("the kit does not hold", need)
	}
}

func TestWorkModelEvidence(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1000000, 0)
	uuid := "GPU-11111111-2222-3333-4444-555555555555"
	a, b := hw.Fingerprint(uuid), hw.Fingerprint("second")
	card := func(fp string, mb int64) hw.Card {
		return hw.Card{Fingerprint: fp, Numbers: map[string]*int64{"memory_total_mb": &mb}}
	}
	write := func(at time.Time, cards ...hw.Card) {
		t.Helper()
		d := hw.Detail{At: at.Unix(), CardsState: "read", Cards: cards}
		if err := hw.Write(dir, d); err != nil {
			t.Fatal(err)
		}
		if err := Record(dir, d); err != nil {
			t.Fatal(err)
		}
	}
	check := func(at time.Time, slot, id, answer string, allowed bool) {
		t.Helper()
		p, _ := physical(dir, slot, at)
		if p.Model != answer || (p.Refusal(id, id) == "") != allowed {
			t.Fatalf("slot %q settings %q: %+v", slot, id, p)
		}
	}
	check(now, "", "text-48gb", "", false)
	check(now, "", "text-12gb", "", true)
	write(now, card(a, 16000), card(b, 50000))
	check(now, "", "text-48gb", "text-12gb", false)
	check(now, uuid, "text-12gb", "text-12gb", true)
	check(now, "second", "text-48gb", "text-48gb", true)
	unavailable := hw.Detail{At: now.Add(5 * time.Minute).Unix(), CardsState: "not_read", CardsReason: "timeout"}
	if err := hw.Write(dir, unavailable); err != nil {
		t.Fatal(err)
	}
	if err := Record(dir, unavailable); err != nil {
		t.Fatal(err)
	}
	check(now.Add(5*time.Minute), "", "text-12gb", "text-12gb", true)
	p, _ := physical(dir, "", now.Add(5*time.Minute))
	for _, ids := range [][2]string{{"text-48gb", "text-12gb"}, {"text-12gb", "text-48gb"}, {"text-48gb", "text-48gb"}} {
		if p.Refusal(ids[0], ids[1]) == "" {
			t.Fatal(ids)
		}
	}
	write(now.Add(time.Hour), card(a, 0), card(b, 50000))
	check(now.Add(time.Hour), "", "text-12gb", "text-12gb", true)
	write(now.Add(49*time.Hour), card(a, 0), card(b, 50000))
	check(now.Add(49*time.Hour), "", "text-24gb", "", false)
	write(now, card(b, 50000))
	check(now, "", "text-48gb", "text-48gb", true)
	check(now, uuid, "text-8gb", "", false)
	check(now.Add(time.Hour), "", "text-48gb", "", false)
	write(now, card(a, 7000))
	check(now, "", "text-8gb", "", false)
	write(now, card(a, 16000))
	forged := hw.Detail{At: now.Unix(), CardsState: "read", Cards: []hw.Card{card(a, 50000)}}
	if err := hw.Write(dir, forged); err != nil {
		t.Fatal(err)
	}
	check(now, "", "text-48gb", "", false)
	write(now, card(a, 50000))
	raw := strings.Replace(string(forged.JSON()), `"schema":1`, `"schema":2`, 1)
	if err := os.WriteFile(filepath.Join(dir, hw.DetailName), []byte(raw), 0644); err != nil {
		t.Fatal(err)
	}
	var receipt snapshot
	if err := json.Unmarshal(readFile(dir, cacheFile), &receipt); err != nil {
		t.Fatal(err)
	}
	receipt.Digest = digest([]byte(raw))
	v, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, cacheFile), v, 0600); err != nil {
		t.Fatal(err)
	}
	check(now, "", "text-48gb", "", false)
}
