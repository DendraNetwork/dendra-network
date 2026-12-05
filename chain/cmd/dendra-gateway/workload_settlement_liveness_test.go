package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
)

const legacyMissingPrimary = "the dry run of settle-semantic gave no gas estimate, nothing was sent: failed to execute message; message index: 0: primary commit missing -> optimistic settlement impossible: invalid request"

func livenessGateway(t *testing.T, retries int, message string, openUntil, debitUntil int64) (*gateway, *signerIndex, string) {
	t.Helper()
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	idx := installSignerIndex(t, g.payer)
	registry := `"query modelregistry current-models") h=41; echo`
	dry := `*" --dry-run "*) echo 'gas estimate: 1000'; exit 0;;`
	if strings.Count(deliveryCLI, registry) != 1 || strings.Count(deliveryCLI, dry) != 1 {
		t.Fatal("fixture CLI changed: bench edits would not apply")
	}
	script := strings.Replace(deliveryCLI, registry, `"query modelregistry current-models") [ ! -e "$DENDRA_TEST_TX_LOG.noreg" ] || exit 2; h=$(cat "$DENDRA_TEST_TX_LOG.head"); [ ! -e "$DENDRA_TEST_TX_LOG.ahead" ] || h=$((h+2)); echo`, 1)
	script = strings.Replace(script, dry, `*" --dry-run "*) if [ "$3" = settle-semantic ] && [ -e "$DENDRA_TEST_TX_LOG.seq" ]; then echo 'account sequence mismatch, expected 7, got 6: incorrect account sequence'; exit 1; fi; echo 'gas estimate: 1000'; exit 0;;`, 1)
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "workload-receipts")
	if _, err := journalGeneration(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, deliveryID), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ledger"), []byte("open-job\n"), 0600); err != nil {
		t.Fatal(err)
	}
	receipt := workloadReceipt{JobID: deliveryID, OpenUntil: openUntil, DebitUntil: debitUntil, Miner: "dm1", Model: "bench-text", Hashes: []string{strings.Repeat("A", 64)}, Retries: &retries, Message: message}
	body, err := json.Marshal(map[string]any{"workload": receipt, "model": "bench-text", "dendra": map[string]string{"job_id": deliveryID}, "choices": []completionChoice{{Message: choiceMessage{Role: "assistant", Content: "42"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = storeReply(filepath.Join(root, deliveryID), workloadReply{200, body}); err != nil {
		t.Fatal(err)
	}
	if err = storeJournalJSON(root, "budget", reservationBook{Version: 5, Jobs: map[string]signerReservation{}}); err != nil {
		t.Fatal(err)
	}
	return g, idx, dir
}

// One client turn: the driver read head `head` and authorizes until head+2.
// "ahead": the gateway's registry read lands two blocks later (latency drift).
// "noreg": the registry read fails. "seq": the settlement dry run meets a sequence mismatch.
func settlementTurn(t *testing.T, g *gateway, idx *signerIndex, dir string, head int64, flags ...string) {
	t.Helper()
	ledger := filepath.Join(dir, "ledger")
	if err := os.WriteFile(ledger+".head", []byte(fmt.Sprint(head)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"ahead", "noreg", "seq"} {
		os.Remove(ledger + "." + f)
	}
	for _, f := range flags {
		if err := os.WriteFile(ledger+"."+f, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	idx.height = head
	w := deliveryRequest(t, g, "/internal/workload/settle", head+2)
	r := savedSettlementReceipt(t, dir)
	retries := -1
	if r.Retries != nil {
		retries = *r.Retries
	}
	_, can := workloadbudget.SettlementAttempts(r.Message, r.Retries)
	if len(flags) > 0 && (w.Code != 200 || retries != 0 || !can) {
		t.Fatalf("unsigned settlement consumed a retry or became terminal: %+v", r)
	}
	signed, _ := os.ReadFile(ledger)
	t.Logf("turn head=%d flags=%v -> HTTP %d, retries=%d, retriable=%v, signed=%q, message=%q", head, flags, w.Code, retries, can, signed, r.Message)
}

func savedSettlementReceipt(t *testing.T, dir string) workloadReceipt {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "workload-receipts", deliveryID, "reply"))
	if err != nil {
		t.Fatal(err)
	}
	var entry privateJournalEntry
	if err = json.Unmarshal(raw, &entry); err != nil {
		t.Fatal(err)
	}
	var doc struct{ Workload workloadReceipt }
	if err = json.Unmarshal(entry.Body, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Workload
}

func requireSettlement(t *testing.T, dir string) {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(dir, "ledger"))
	if string(raw) != "open-job\nsettle-semantic\n" {
		t.Fatalf("settlement never signed after the transient condition cleared: ledger=%q", raw)
	}
}

func TestSettlementLiveness(t *testing.T) {
	t.Run("legacy_unsigned_quota", func(t *testing.T) {
		g, idx, dir := livenessGateway(t, 2, workloadbudget.DeferredSettlement+"late settlement authorization has expired", 18350, 18565)
		settlementTurn(t, g, idx, dir, 22400)
		requireSettlement(t, dir)
	})
	t.Run("wc81_far_head_clean", func(t *testing.T) {
		g, idx, dir := livenessGateway(t, 0, legacyMissingPrimary, 18350, 18565)
		settlementTurn(t, g, idx, dir, 22400)
		requireSettlement(t, dir)
	})
	t.Run("wc81_one_drift_then_clean", func(t *testing.T) {
		g, idx, dir := livenessGateway(t, 0, legacyMissingPrimary, 18350, 18565)
		settlementTurn(t, g, idx, dir, 22400, "ahead")
		settlementTurn(t, g, idx, dir, 22404)
		requireSettlement(t, dir)
	})
	t.Run("wc81_two_drifts_then_clean", func(t *testing.T) {
		g, idx, dir := livenessGateway(t, 0, legacyMissingPrimary, 18350, 18565)
		settlementTurn(t, g, idx, dir, 22400, "ahead")
		settlementTurn(t, g, idx, dir, 22404, "ahead")
		settlementTurn(t, g, idx, dir, 22408)
		settlementTurn(t, g, idx, dir, 22412)
		requireSettlement(t, dir)
	})
	t.Run("fresh_three_drifts_then_clean", func(t *testing.T) {
		g, idx, dir := livenessGateway(t, 0, workloadbudget.WaitingForPrimary, 40, 40)
		settlementTurn(t, g, idx, dir, 41, "ahead")
		settlementTurn(t, g, idx, dir, 45, "ahead")
		settlementTurn(t, g, idx, dir, 49, "ahead")
		settlementTurn(t, g, idx, dir, 53)
		requireSettlement(t, dir)
	})
	t.Run("wc81_registry_unreadable_twice", func(t *testing.T) {
		g, idx, dir := livenessGateway(t, 0, legacyMissingPrimary, 18350, 18565)
		settlementTurn(t, g, idx, dir, 22400, "noreg")
		settlementTurn(t, g, idx, dir, 22404, "noreg")
		settlementTurn(t, g, idx, dir, 22408)
		requireSettlement(t, dir)
	})
	t.Run("wc81_index_unreadable_five", func(t *testing.T) {
		g, idx, dir := livenessGateway(t, 0, legacyMissingPrimary, 18350, 18565)
		idx.unavailable = true
		for i := int64(0); i < 5; i++ {
			settlementTurn(t, g, idx, dir, 22400+4*i)
		}
		idx.unavailable = false
		settlementTurn(t, g, idx, dir, 22420)
		requireSettlement(t, dir)
	})
	t.Run("wc81_one_sequence_mismatch", func(t *testing.T) {
		g, idx, dir := livenessGateway(t, 0, legacyMissingPrimary, 18350, 18565)
		settlementTurn(t, g, idx, dir, 22400, "seq")
		settlementTurn(t, g, idx, dir, 22404)
		requireSettlement(t, dir)
	})
}
