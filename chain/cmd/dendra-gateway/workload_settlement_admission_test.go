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

type lateBench struct {
	g      *gateway
	idx    *signerIndex
	cli    string
	ledger string
	root   string
}

func newLateBench(t *testing.T) lateBench {
	t.Helper()
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	b := lateBench{g: g, idx: installSignerIndex(t, g.payer), cli: filepath.Join(dir, "dendrad"), ledger: filepath.Join(dir, "ledger"), root: filepath.Join(dir, "workload-receipts")}
	if _, err := journalGeneration(b.root); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(b.root, deliveryID), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.ledger, []byte("open-job\n"), 0600); err != nil {
		t.Fatal(err)
	}
	retries := 0
	receipt := workloadReceipt{JobID: deliveryID, OpenUntil: 40, DebitUntil: 40, Miner: "dm1", Model: "bench-text", Hashes: []string{strings.Repeat("A", 64)}, Retries: &retries, Message: "the dry run of settle-semantic gave no gas estimate, nothing was sent: primary commit missing -> optimistic settlement impossible"}
	body, err := json.Marshal(map[string]any{"workload": receipt, "model": "bench-text", "dendra": map[string]string{"job_id": deliveryID}, "choices": []completionChoice{{Message: choiceMessage{Role: "assistant", Content: "42"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = storeReply(filepath.Join(b.root, deliveryID), workloadReply{200, body}); err != nil {
		t.Fatal(err)
	}
	if err = storeJournalJSON(b.root, "budget", reservationBook{Version: 5, Jobs: map[string]signerReservation{}}); err != nil {
		t.Fatal(err)
	}
	g.cfg.dayBudget = 111
	return b
}

// cliAt writes the counting CLI with the registry at the given height and an optional rewrite.
func (b lateBench) cliAt(t *testing.T, registry string, rewrite func(string) string) {
	t.Helper()
	script := strings.Replace(deliveryCLI, "h=41; echo", "h="+registry+"; echo", 1)
	script = strings.Replace(script, `"query jobs params")`, `"query jobs get-job") echo '{"job":{"job_id":"w0123456789abcdef0123456789abcdef","state":"open"}}';;
 "query jobs params")`, 1)
	if rewrite != nil {
		script = rewrite(script)
	}
	if err := os.WriteFile(b.cli, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
}

func (b lateBench) settle(t *testing.T, head int64) string {
	t.Helper()
	b.idx.height = head
	reply := deliveryRequest(t, b.g, "/internal/workload/settle", head+2)
	var doc struct{ Workload workloadReceipt }
	_ = json.Unmarshal(reply.Body.Bytes(), &doc)
	retries := -1
	if doc.Workload.Retries != nil {
		retries = *doc.Workload.Retries
	}
	_, eligible := workloadbudget.SettlementAttempts(doc.Workload.Message, doc.Workload.Retries)
	signed, _ := os.ReadFile(b.ledger)
	t.Logf("head=%d status=%d retries=%d eligible=%v ledger=%q message=%q", head, reply.Code, retries, eligible, signed, doc.Workload.Message)
	return string(signed)
}

func TestSettlementAdmissionRecovery(t *testing.T) {
	t.Run("control_timely", func(t *testing.T) {
		b := newLateBench(t)
		b.cliAt(t, "43", nil)
		if got := b.settle(t, 43); got != "open-job\nsettle-semantic\n" {
			t.Fatalf("control did not settle: %q", got)
		}
	})
	t.Run("two_deferrals_then_timely", func(t *testing.T) {
		b := newLateBench(t)
		// The registry read under the signing lock is two blocks past the driver's head each time.
		b.cliAt(t, "44", nil)
		b.settle(t, 41)
		b.cliAt(t, "45", nil)
		b.settle(t, 42)
		b.cliAt(t, "43", nil)
		if got := b.settle(t, 43); got != "open-job\nsettle-semantic\n" {
			t.Fatalf("timely late settlement refused after two unsigned deferrals: %q", got)
		}
	})
	t.Run("dry_run_unreachable_then_timely", func(t *testing.T) {
		b := newLateBench(t)
		b.cliAt(t, "41", func(s string) string {
			return strings.Replace(s, `case " $* " in *" --dry-run "*) echo 'gas estimate: 1000'; exit 0;; esac`,
				`case " $* " in *" --dry-run "*) if [ "$3" = settle-semantic ]; then echo 'Error: post failed: dial tcp 127.0.0.1:26657: connect: connection refused'; exit 1; fi; echo 'gas estimate: 1000'; exit 0;; esac`, 1)
		})
		b.settle(t, 41)
		b.cliAt(t, "42", nil)
		if got := b.settle(t, 42); got != "open-job\nsettle-semantic\n" {
			t.Fatalf("one unreachable dry run ended the late retry for good: %q", got)
		}
	})
	t.Run("checktx_sequence_then_timely", func(t *testing.T) {
		b := newLateBench(t)
		b.cliAt(t, "41", func(s string) string {
			return strings.Replace(s, `echo "$3" >> "$DENDRA_TEST_TX_LOG"`, `if [ "$3" = settle-semantic ]; then echo '{"txhash":"'"$B"'","code":32,"raw_log":"account sequence mismatch, expected 2, got 1: incorrect account sequence"}'; exit 0; fi
   echo "$3" >> "$DENDRA_TEST_TX_LOG"`, 1)
		})
		b.settle(t, 41)
		refused := savedSettlementReceipt(t, filepath.Dir(b.root))
		if _, eligible := workloadbudget.SettlementAttempts(refused.Message, refused.Retries); eligible {
			t.Fatal("broadcast response was immediately eligible")
		}
		b.idx.height = 43
		deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
		if got := savedSettlementReceipt(t, filepath.Dir(b.root)); got.Message != refused.Message {
			t.Fatal("refusal reopened within its signed window")
		}
		b.cliAt(t, "44", nil)
		if got := b.settle(t, 44); got != "open-job\nsettle-semantic\n" {
			t.Fatalf("one CheckTx sequence refusal (no fee) ended the late retry for good: %q", got)
		}
	})
}

func TestInterruptedSettlementRecovery(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed_%t", indexed), func(t *testing.T) {
			b := newLateBench(t)
			receipt := savedSettlementReceipt(t, filepath.Dir(b.root))
			reservation, err := b.g.payer.reserveSettlement(b.root, receipt, 43)
			if err != nil {
				t.Fatal(err)
			}
			m := &txMeter{workloadID: deliveryID, openUntil: 40, debitUntil: 40, primary: receipt.Miner,
				retryUntil: 43, reservation: &reservation,
				delivery: &privateDelivery{Model: receipt.Model, Answer: "42", Opening: receipt}}
			deadline, err := b.g.payer.privateSigningDeadline("settle-semantic", m)
			if err != nil || deadline != 43 {
				t.Fatal("missing pre-simulation intent", deadline, err)
			}
			if err = b.g.payer.consumeWorkload(m, signerAddress, "settle-semantic", "100", deadline); err != nil {
				t.Fatal(err)
			}
			// Both crash points have the consumed gas slot and the same journal.
			b.idx.settlement = indexed
			b.idx.height = 43
			deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
			if !savedSettlementReceipt(t, filepath.Dir(b.root)).Interrupted {
				t.Fatal("intent cleared before its last inclusion height")
			}
			b.idx.height = 44
			b.idx.unavailable = true
			deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
			if !savedSettlementReceipt(t, filepath.Dir(b.root)).Interrupted {
				t.Fatal("uncertain index cleared the intent")
			}
			b.idx.unavailable = false
			deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
			got := savedSettlementReceipt(t, filepath.Dir(b.root))
			if got.Interrupted {
				t.Fatal("expired settlement intent still interrupted")
			}
			_, eligible := workloadbudget.SettlementAttempts(got.Message, got.Retries)
			if indexed {
				if eligible || len(got.Hashes) != 2 || got.Hashes[1] != strings.Repeat("B", 64) {
					t.Fatalf("missing indexed broadcast: %+v", got)
				}
			} else {
				if !eligible || *got.Retries != 0 {
					t.Fatal("unsigned intent consumed a settlement")
				}
				b.cliAt(t, "44", nil)
				if got := b.settle(t, 44); got != "open-job\nsettle-semantic\n" {
					t.Fatal("recovered settlement did not sign")
				}
				booked, err := readJobReservation(b.root, deliveryID)
				if err != nil || booked.Calls != 2 {
					t.Fatal("unsigned intent consumed a signer slot", booked, err)
				}
			}
		})
	}
}

func TestSettlementHeadAfterBudgetReads(t *testing.T) {
	b := newLateBench(t)
	b.cliAt(t, "41", nil)
	transport := b.g.payer.http.Transport
	balances := 0
	b.g.payer.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(r)
		if strings.Contains(r.URL.Path, "/balances/") {
			balances++
			if balances == 2 {
				b.idx.height = 43
			}
		}
		return resp, err
	})
	if got := b.settle(t, 41); got != "open-job\n" {
		t.Fatal("signed after the window expired during the budget reads")
	}
	b.cliAt(t, "44", nil)
	if got := b.settle(t, 44); got != "open-job\nsettle-semantic\n" {
		t.Fatal("did not recover from an expired signing window")
	}
}

func TestFreshIncludedSettlementIsFinal(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	script := strings.Replace(deliveryCLI, `"query tx") h=42;`, `"query tx") if [ "$3" = "$B" ]; then echo '{"txhash":"'"$B"'","height":"43","code":7,"raw_log":"settlement failed"}'; exit 0; fi; h=42;`, 1)
	script = strings.Replace(script, `"query jobs params")`, `"query jobs get-job") echo '{"job":{"job_id":"w0123456789abcdef0123456789abcdef","state":"open"}}';;
 "query jobs params")`, 1)
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	deliveryPost(t, g, workloadPath)
	raw, err := os.ReadFile(filepath.Join(dir, "ledger"))
	if err != nil || string(raw) != "open-job\nsettle-semantic\n" {
		t.Fatalf("repeated an included settlement: %q, %v", raw, err)
	}
}

func TestSettlementJournalPrimary(t *testing.T) {
	b := newLateBench(t)
	dir := filepath.Join(b.root, deliveryID)
	r := savedSettlementReceipt(t, filepath.Dir(b.root))
	m := &txMeter{workloadID: deliveryID, openUntil: r.OpenUntil, debitUntil: r.DebitUntil, primary: "dm2",
		delivery: &privateDelivery{Model: r.Model, Answer: "42", Opening: r}}
	reply, err := m.delivery.reply(m, r)
	if err != nil {
		t.Fatal(err)
	}
	if err = storeReply(dir, reply); err != nil {
		t.Fatal(err)
	}
	resp := deliveryRequest(t, b.g, "/internal/workload/settle", 43)
	raw, err := os.ReadFile(b.ledger)
	if resp.Code != 422 || !strings.Contains(resp.Body.String(), "journal miner differs from the first committee seat") || err != nil || string(raw) != "open-job\n" {
		t.Fatalf("journal miner mismatch missed: %d %s %q", resp.Code, resp.Body, raw)
	}
}
