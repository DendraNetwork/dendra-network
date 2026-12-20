package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func TestSettlementRespectsDeclarationWindow(t *testing.T) {
	for _, phase := range []string{"reserve", "sign"} {
		t.Run(phase, func(t *testing.T) {
			b := newLateBench(t)
			c := b.g.payer
			r := savedSettlementReceipt(t, filepath.Dir(b.root))
			const head int64 = 51
			b.idx.height = head
			until := head + workloadbudget.SettlementBlocks
			var check func() error
			if phase == "sign" {
				reservation, err := c.reserveSettlement(b.root, r, until, nil)
				if err != nil {
					t.Fatal(err)
				}
				m := &txMeter{workloadID: r.JobID, primary: r.Miner, debitUntil: until, retryUntil: until,
					reservation: &reservation, delivery: &privateDelivery{Opening: r, Answer: "42"}}
				check = func() error {
					return c.consumeWorkload(m, signerAddress, "settle-semantic", "", until)
				}
			} else {
				check = func() error {
					_, err := c.reserveSettlement(b.root, r, until, nil)
					return err
				}
			}
			attempt := (workloadbudget.DeclarationAttempt{}).Start(head - workloadbudget.DeclarationWindow)
			if err := storeJournalJSON(filepath.Join(b.root, r.JobID), "declaration", attempt); err != nil {
				t.Fatal(err)
			}
			if err := check(); !errors.Is(err, errDeclarationDeferred) {
				t.Fatalf("settlement at the declaration deadline returned %v", err)
			}
			b.idx.height++
			if err := check(); err != nil {
				t.Fatalf("settlement after the declaration deadline: %v", err)
			}
		})
	}
}

// The late window bounds the driver authorization, never the signed timeout:
// the gateway still signs no later than the height the driver saved.
func TestLateSettlementWindowBounds(t *testing.T) {
	const head int64 = 51
	const late = workloadbudget.LateSettlementBlocks
	t.Run("reserve", func(t *testing.T) {
		b := newLateBench(t)
		b.idx.height = head
		r := savedSettlementReceipt(t, filepath.Dir(b.root))
		for _, until := range []int64{head, head + late + 1} {
			if _, err := b.g.payer.reserveSettlement(b.root, r, until, nil); err == nil {
				t.Fatalf("reserved a late settlement until %d at indexed head %d", until, head)
			}
		}
		if _, err := b.g.payer.reserveSettlement(b.root, r, head+late, nil); err != nil {
			t.Fatalf("refused a late settlement until %d at indexed head %d: %v", head+late, head, err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		b := newLateBench(t)
		b.cliAt(t, fmt.Sprint(head), nil)
		r := savedSettlementReceipt(t, filepath.Dir(b.root))
		m := &txMeter{workloadID: deliveryID, openUntil: r.OpenUntil, debitUntil: r.DebitUntil, primary: r.Miner,
			retryUntil: head + 3, delivery: &privateDelivery{Model: r.Model, Answer: "42", Opening: r}}
		if _, until, err := b.g.payer.privateSigningDeadline("settle-semantic", m); err != nil || until != head+3 {
			t.Fatalf("late deadline at registry %d with authorization %d is %d (%v), want %d", head, head+3, until, err, head+3)
		}
		m.retryUntil = 0
		if _, until, err := b.g.payer.privateSigningDeadline("settle-semantic", m); err != nil || until != head+workloadbudget.SettlementBlocks {
			t.Fatalf("answer-time deadline at registry %d is %d (%v), want %d", head, until, err, head+workloadbudget.SettlementBlocks)
		}
	})
	t.Run("guard", func(t *testing.T) {
		b := newLateBench(t)
		b.idx.height = head
		r := savedSettlementReceipt(t, filepath.Dir(b.root))
		reservation, err := b.g.payer.reserveSettlement(b.root, r, head+1, nil)
		if err != nil {
			t.Fatal(err)
		}
		m := &txMeter{workloadID: deliveryID, openUntil: r.OpenUntil, debitUntil: head + 2, primary: r.Miner,
			retryUntil: head + 1, reservation: &reservation, delivery: &privateDelivery{Model: r.Model, Answer: "42", Opening: r}}
		err = b.g.payer.consumeWorkload(m, signerAddress, "settle-semantic", "100", head+2)
		booked, readErr := readJobReservation(b.root, deliveryID)
		if err == nil || readErr != nil || booked.Calls != reservation.Calls {
			t.Fatalf("consumed a signed timeout %d above the driver authorization %d: %v, calls %d -> %d (%v)", head+2, head+1, err, reservation.Calls, booked.Calls, readErr)
		}
		if !strings.Contains(err.Error(), fmt.Sprint(head+2)) || !strings.Contains(err.Error(), fmt.Sprint(head+1)) {
			t.Fatalf("refusal %q does not name the signed timeout %d and the authorization %d", err, head+2, head+1)
		}
		// Control: the same reservation consumes at the authorized height.
		m.retryUntil = head + 2
		if err := b.g.payer.consumeWorkload(m, signerAddress, "settle-semantic", "100", head+2); err != nil {
			t.Fatalf("authorized signed timeout %d refused: %v", head+2, err)
		}
	})
}

func TestAcknowledgedSettlementCapsIndexedCalls(t *testing.T) {
	for _, tc := range []struct {
		name    string
		heights []int64
		wantErr bool
	}{
		{"one_call_left", []int64{44}, false},
		{"calls_exhausted", []int64{44, 45}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newLateBench(t)
			b.g.cfg.dayBudget = 200
			b.idx.height, b.idx.settlement, b.idx.settlementCode = 50, true, 11
			b.idx.laterSettlementHeights = tc.heights
			r := savedSettlementReceipt(t, filepath.Dir(b.root))
			legacy := acknowledgedSettlement{Hash: r.Hashes[0], Fee: 100, Cutoff: 40}
			reservation, err := b.g.payer.reserveSettlement(b.root, r, 52, &legacy)
			if tc.wantErr {
				if err == nil || err.Error() != "invalid or exhausted settlement allowance" {
					t.Fatalf("exhausted calls left an allowance: %+v, %v", reservation, err)
				}
			} else if err != nil || reservation.Calls != workloadbudget.PricedSettlements {
				t.Fatalf("last priced call was unavailable: %+v, %v", reservation, err)
			}
		})
	}
}

func TestDeclarationDoesNotConsumeSettlementAttempt(t *testing.T) {
	b := newLateBench(t)
	b.idx.height, b.idx.settlementCode = 51, 11
	b.idx.settlement, b.idx.declaration = true, true
	b.idx.laterSettlementHeights = []int64{46}
	r := savedSettlementReceipt(t, filepath.Dir(b.root))
	r.Reopenings = []workloadobs.SettlementReopening{{Hash: strings.Repeat("B", 64), Until: 43, Head: 44, Code: new(uint32(11))}}
	r.DebitUntil = 47
	r.Hashes = append(r.Hashes, strings.Repeat("C", 64))
	r.Retries = new(1)
	r.Message = workloadbudget.FailedSettlement + "out of gas"
	body, _ := json.Marshal(map[string]any{"workload": r, "model": r.Model, "dendra": map[string]string{"job_id": r.JobID}, "choices": []completionChoice{{Message: choiceMessage{Role: "assistant", Content: "42"}}}})
	dir := filepath.Join(b.root, deliveryID)
	if err := storeReply(dir, workloadReply{200, body}); err != nil {
		t.Fatal(err)
	}
	deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
	got := savedSettlementReceipt(t, filepath.Dir(b.root))
	if _, ok := workloadbudget.SettlementAttempts(got.Message, got.Retries); !ok || len(got.Reopenings) != 2 {
		t.Fatalf("two settlement failures and a declaration exhausted attempts: %+v", got)
	}
}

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

func TestInterruptedOpeningBeforeDeliveryJournal(t *testing.T) {
	b := newLateBench(t)
	b.idx.height = 45
	m := txMeter{workloadID: deliveryID, openUntil: 42, debitUntil: 42}
	home := filepath.Dir(b.root)
	if err := m.persistDeadline(home); err != nil {
		t.Fatal(err)
	}
	restarted := deliveryGateway(t, home)
	restarted.payer.chainIDv = "workload-test"
	restarted.payer.http.Transport = b.g.payer.http.Transport
	h, err := restarted.payer.budgetSnapshot(signerAddress, deliveryID)
	if err != nil || h.Openings[deliveryID].Fee != 100 {
		t.Fatalf("fixture did not include the opening: %+v %v", h, err)
	}
	for _, path := range []string{"/internal/workload/reconcile", workloadPath} {
		reply := deliveryPost(t, restarted, path)
		if reply.Code != http.StatusGone || !strings.Contains(reply.Body.String(), "dispatch_interrupted") {
			t.Fatalf("the opening intent without a delivery journal returned %d %s", reply.Code, reply.Body)
		}
	}
	raw, err := os.ReadFile(b.ledger)
	if err != nil || string(raw) != "open-job\n" {
		t.Fatalf("replayed the opening or settled without a delivery key: %q %v", raw, err)
	}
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
			reservation, err := b.g.payer.reserveSettlement(b.root, receipt, 43, nil)
			if err != nil {
				t.Fatal(err)
			}
			m := &txMeter{workloadID: deliveryID, openUntil: 40, debitUntil: 40, primary: receipt.Miner,
				retryUntil: 43, reservation: &reservation,
				delivery: &privateDelivery{Model: receipt.Model, Answer: "42", Opening: receipt}}
			_, deadline, err := b.g.payer.privateSigningDeadline("settle-semantic", m)
			if err != nil || deadline != 43 {
				t.Fatal("missing signing deadline", deadline, err)
			}
			if err = m.persistSigningDeadline("settle-semantic", b.g.cfg.homeDir, deadline); err != nil {
				t.Fatal(err)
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

func TestAcknowledgedOpeningPaysFromIndexedCommit(t *testing.T) {
	b := newLateBench(t)
	b.idx.height = 45
	b.cliAt(t, "45", nil)
	dir := filepath.Join(b.root, deliveryID)
	if err := storeReply(dir, workloadReply{410, json.RawMessage(`{"status":"acknowledged"}`)}); err != nil {
		t.Fatal(err)
	}
	generation, err := journalGeneration(b.root)
	if err != nil {
		t.Fatal(err)
	}
	call := func(cutoff, hash, previous string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/internal/workload/settle", nil)
		for name, value := range map[string]string{
			"Authorization": "Bearer " + b.g.cfg.apiKey, "X-Dendra-Journal": generation, "X-Dendra-Job": deliveryID,
			"X-Dendra-Gas": "10", "X-Dendra-Fee": "100", "X-Dendra-Settlement-Until": fmt.Sprint(b.idx.height + 2),
			"X-Dendra-Legacy-Cutoff": cutoff, "X-Dendra-Opening-Hash": hash, "X-Dendra-Prior-Until": previous,
		} {
			r.Header.Set(name, value)
		}
		out := httptest.NewRecorder()
		b.g.ServeHTTP(out, r)
		return out
	}
	hash := strings.Repeat("A", 64)
	expireBeforeSigning := func() {
		t.Helper()
		head := b.idx.height
		until := head + workloadbudget.SettlementBlocks
		transport := b.g.payer.http.Transport
		defer func() { b.g.payer.http.Transport = transport }()
		headsAfterIntent := 0
		b.g.payer.http.Transport = signerTransport(func(r *http.Request) (*http.Response, error) {
			persisted, err := readAcknowledgedSettlement(dir)
			if err == nil && persisted.Until == until && strings.HasSuffix(r.URL.Path, "/blocks/latest") {
				headsAfterIntent++
				if headsAfterIntent == 2 {
					b.idx.height = until
					defer func() { b.idx.height = head }()
				}
			}
			return transport.RoundTrip(r)
		})
		expired := call("44", hash, "42")
		if headsAfterIntent != 2 || expired.Code != http.StatusAccepted || expired.Body.String() != `{"status":"acknowledged settlement not sent"}` {
			t.Errorf("an authorization that expired before signing returned %d: %s", expired.Code, expired.Body)
		}
		if raw, _ := os.ReadFile(b.ledger); string(raw) != "open-job\n" {
			t.Fatalf("signed an expired acknowledged settlement: %q", raw)
		}
	}
	if err := acknowledgeWorkload(dir); err != nil {
		t.Fatal(err)
	}
	call("44", hash, "42")
	if raw, _ := os.ReadFile(b.ledger); string(raw) != "open-job\n" {
		t.Fatalf("reopened a journal acknowledged by this version: %q", raw)
	}
	if err := storeReply(dir, workloadReply{410, json.RawMessage(`{"status":"acknowledged"}`)}); err != nil {
		t.Fatal(err)
	}
	call("39", hash, "42")
	call("44", strings.Repeat("F", 64), "42")
	if raw, _ := os.ReadFile(b.ledger); string(raw) != "open-job\n" {
		t.Fatalf("signed without a matching older opening: %q", raw)
	}
	expireBeforeSigning()
	if saved, err := readAcknowledgedSettlement(dir); err != nil || saved.Until != 0 {
		t.Errorf("an unsent first settlement left a signed attempt: %+v %v", saved, err)
	}
	// A pre-broadcast crash consumes the durable authorization even when no gas is indexed.
	intent := acknowledgedSettlement{Hash: hash, Fee: 100, Cutoff: 44, Attempts: workloadbudget.PricedSettlements, Until: 45}
	b.idx.height = 46
	b.cliAt(t, "46", nil)
	if err := storeJournalJSON(dir, "acknowledged-settlement", intent); err != nil {
		t.Fatal(err)
	}
	call("44", hash, "42")
	if raw, _ := os.ReadFile(b.ledger); string(raw) != "open-job\n" {
		t.Fatalf("signed beyond the acknowledged settlement attempt cap: %q", raw)
	}
	// A restart after saving an intent leaves the entire signed window held.
	intent.Attempts = 1
	for _, window := range []struct {
		saved int64
		prior string
	}{{45, "46"}, {47, "42"}} {
		intent.Until = window.saved
		if err := storeJournalJSON(dir, "acknowledged-settlement", intent); err != nil {
			t.Fatal(err)
		}
		reply := call("44", hash, window.prior)
		if reply.Code != http.StatusAccepted {
			t.Fatalf("outstanding acknowledged window returned %d: %s", reply.Code, reply.Body)
		}
	}
	if raw, _ := os.ReadFile(b.ledger); string(raw) != "open-job\n" {
		t.Fatalf("replayed an outstanding acknowledged settlement: %q", raw)
	}
	b.idx.height = 48
	b.cliAt(t, "48", nil)
	expireBeforeSigning()
	if saved, err := readAcknowledgedSettlement(dir); err != nil || saved != intent {
		t.Errorf("an unsent settlement consumed a signed attempt: %+v %v", saved, err)
	}
	b.idx.height = 51
	b.cliAt(t, "51", nil)
	reply := call("44", hash, "42")
	if raw, _ := os.ReadFile(b.ledger); string(raw) != "open-job\nsettle-semantic\n" || reply.Code != 200 || strings.Contains(reply.Body.String(), "choices") {
		t.Fatalf("legacy settlement did not record payment without an answer: %d %s, ledger %q", reply.Code, reply.Body, raw)
	}
	saved, err := readAcknowledgedSettlement(dir)
	if err != nil || saved.Attempts != 2 || saved.Until != 53 {
		t.Fatalf("new settlement is missing its durable priced attempt: %+v %v", saved, err)
	}
	b.idx.height, b.idx.settlement = 54, true
	b.cliAt(t, "54", nil)
	call("44", hash, "42")
	if raw, _ := os.ReadFile(b.ledger); string(raw) != "open-job\nsettle-semantic\n" {
		t.Fatalf("replayed an indexed payment: %q", raw)
	}
}
