package main

import (
	"encoding/json"
	"fmt"
	"net/http"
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

// The driver read head 22400 and authorizes a late window from it. Every head
// read then finds a new block, as the reservation snapshot, the signing snapshot
// and the last check did on W4, and the registry follows the chain.
func TestLateSettlementSignsWhileHeadAdvances(t *testing.T) {
	const driverHead int64 = 22400
	g, idx, dir := livenessGateway(t, 0, workloadbudget.DeferredSettlement+"a new signer reservation is needed", 18350, 18565)
	ledger := filepath.Join(dir, "ledger")
	idx.height = driverHead
	if err := os.WriteFile(ledger+".head", []byte(fmt.Sprint(driverHead)), 0600); err != nil {
		t.Fatal(err)
	}
	transport := g.payer.http.Transport
	g.payer.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/blocks/latest") {
			idx.height++
			if err := os.WriteFile(ledger+".head", []byte(fmt.Sprint(idx.height)), 0600); err != nil {
				return nil, err
			}
		}
		return transport.RoundTrip(r)
	})
	until := driverHead + workloadbudget.LateSettlementBlocks
	w := deliveryRequest(t, g, "/internal/workload/settle", until)
	r := savedSettlementReceipt(t, dir)
	signed, _ := os.ReadFile(ledger)
	t.Logf("head %d -> %d, until %d: HTTP %d, debit_until %d, ledger %q, message %q", driverHead, idx.height, until, w.Code, r.DebitUntil, signed, r.Message)
	if w.Code != 200 {
		t.Fatalf("late settlement returned HTTP %d: %s", w.Code, w.Body)
	}
	requireSettlement(t, dir)
	if idx.height-driverHead < 3 {
		t.Fatalf("the head advanced %d blocks during the request; the bench needs at least 3", idx.height-driverHead)
	}
	if r.DebitUntil < driverHead || r.DebitUntil > until {
		t.Fatalf("signed timeout %d is outside the driver authorization %d..%d", r.DebitUntil, driverHead, until)
	}
}

// A refusal before signing names the values it read and keeps the job retriable.
func TestLateSettlementRefusalNamesValues(t *testing.T) {
	const head int64 = 22400
	g, idx, dir := livenessGateway(t, 0, workloadbudget.DeferredSettlement+"a new signer reservation is needed", 18350, 18565)
	ledger := filepath.Join(dir, "ledger")
	idx.height = head
	if err := os.WriteFile(ledger+".head", []byte(fmt.Sprint(head)), 0600); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	g.payer.logf = func(format string, args ...any) { fmt.Fprintf(&logs, format+"\n", args...) }
	before := savedSettlementReceipt(t, dir)
	w := deliveryRequest(t, g, "/internal/workload/settle", head)
	var body struct{ Error, Reason string }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	t.Logf("HTTP %d %s; log %q", w.Code, w.Body, logs.String())
	if w.Code != 503 || body.Error != "workload receipt unavailable" {
		t.Fatalf("refusal changed its status or error: %d %s", w.Code, w.Body)
	}
	for _, want := range []string{"until 22400", "indexed head 22400", fmt.Sprintf("22400 < until <= %d", head+workloadbudget.LateSettlementBlocks)} {
		if !strings.Contains(body.Reason, want) {
			t.Fatalf("refusal reason %q does not name %q", body.Reason, want)
		}
	}
	if !strings.Contains(logs.String(), body.Reason) {
		t.Fatalf("gateway log %q does not carry the refusal %q", logs.String(), body.Reason)
	}
	if raw, _ := os.ReadFile(ledger); string(raw) != "open-job\n" {
		t.Fatalf("refused settlement signed: ledger %q", raw)
	}
	after := savedSettlementReceipt(t, dir)
	if after.Message != before.Message || after.Retries == nil || *after.Retries != *before.Retries || after.DebitUntil != before.DebitUntil {
		t.Fatalf("refusal changed the stored receipt: %+v -> %+v", before, after)
	}
	if _, can := workloadbudget.SettlementAttempts(after.Message, after.Retries); !can {
		t.Fatalf("refused settlement is no longer retriable: %+v", after)
	}
}
