package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

func (b lateBench) broadcastAt(t *testing.T, head int64, hash, verdict string) string {
	t.Helper()
	b.cliAt(t, fmt.Sprint(head), func(script string) string {
		script = strings.ReplaceAll(script, strings.Repeat("B", 64), strings.Repeat(hash, 64))
		switch verdict {
		case "hashless":
			return strings.Replace(script, `h=$A; [ "$3" != settle-semantic ] || h=$B`, `echo "connection refused" >&2; exit 1`, 1)
		case "lost":
			return strings.Replace(script, `"query tx") h=42;`, `"query tx") if [ "$3" = "$B" ]; then exit 1; fi; h=42;`, 1)
		case "unknown":
			return strings.Replace(script, `"code":0,"tx":`, `"code":"unreadable","tx":`, 1)
		case "checktx19":
			return strings.Replace(script, `echo '{"txhash":"'"$h"'","code":0}'`, `echo '{"txhash":"'"$h"'","code":19,"raw_log":"tx already exists in cache"}'`, 1)
		case "failed":
			return strings.Replace(script, `"query tx") h=42;`, `"query tx") if [ "$3" = "$B" ]; then echo '{"txhash":"'"$B"'","height":"43","code":11,"raw_log":"out of gas"}'; exit 0; fi; h=42;`, 1)
		}
		return script
	})
	return b.settle(t, head)
}

func TestSettlementBroadcastRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, verdict string
		indexed       bool
		want          int
	}{
		{"lost_in_mempool_then_clean", "lost", false, 2},
		{"included_out_of_gas_then_clean", "failed", true, 2},
		{"control_clean", "paid", true, 1},
		{"hashless_then_indexed_success", "hashless", true, 1},
		{"hashless_then_indexed_failure", "hashless", true, 2},
		{"hashless_then_refunded", "hashless", false, 1},
		{"unknown_then_indexed_success", "unknown", true, 1},
		{"checktx19_then_indexed_success", "checktx19", true, 1},
		{"reported_failure_absent_from_complete_sequence", "failed", false, 2},
	} {
		clockedSettlement(t, tc.name, func(t *testing.T) {
			b := newLateBench(t)
			b.g.cfg.dayBudget = 118 // opening 101 + indexed failure 7 + one gas reserve 10
			b.broadcastAt(t, 41, "B", tc.verdict)
			b.idx.settlement = tc.indexed
			failed := tc.verdict == "failed" || tc.name == "hashless_then_indexed_failure"
			if failed {
				b.idx.settlementCode = 11
			}
			before := savedSettlementReceipt(t, filepath.Dir(b.root))
			for _, head := range []int64{43, 44, 45} {
				b.idx.height = head
				b.idx.unavailable = head == 44
				b.idx.lagging = head == 45
				if b.idx.lagging {
					b.idx.settlement = true
				}
				deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
				r := savedSettlementReceipt(t, filepath.Dir(b.root))
				if r.Message != before.Message {
					t.Fatalf("reopened on incomplete proof at %d: %+v", head, r)
				}
			}
			b.idx.lagging, b.idx.settlement = false, tc.indexed
			b.idx.refund = tc.name == "hashless_then_refunded"
			if tc.indexed && failed {
				b.g.cfg.dayBudget--
				if got := b.broadcastAt(t, 59, "C", "paid"); strings.Count(got, "settle-semantic\n") != 1 {
					t.Fatal("signed one unit above the daily cap", got)
				}
				b.g.cfg.dayBudget++
			}
			got := b.broadcastAt(t, 60, "C", "paid")
			if strings.Count(got, "settle-semantic\n") != tc.want {
				t.Fatalf("want %d broadcasts, ledger %q", tc.want, got)
			}
			if tc.name == "hashless_then_indexed_success" {
				r := savedSettlementReceipt(t, filepath.Dir(b.root))
				if r.UnknownBroadcast || len(r.Hashes) != 2 || r.Hashes[1] != strings.Repeat("B", 64) {
					t.Fatalf("missing indexed settlement hash: %+v", r)
				}
			}
			if tc.want == 2 {
				r := savedSettlementReceipt(t, filepath.Dir(b.root))
				if len(r.Reopenings) != 1 || r.Reopenings[0].Hash != strings.Repeat("B", 64) || r.Reopenings[0].Until != 43 || r.Reopenings[0].Head <= 43 || (r.Reopenings[0].Code != nil) != tc.indexed {
					t.Fatalf("missing broadcast proof in journal: %+v", r.Reopenings)
				}
			}
			if more := b.broadcastAt(t, 70, "D", "paid"); more != got {
				t.Fatalf("signed again after success: %q", more)
			}
		})
	}
}

func TestFeeFreeSettlementRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, verdict string
		losses        int
	}{
		{"hashless_broadcast_then_clean", "hashless", 1},
		{"three_lost_then_clean", "lost", 3},
	} {
		clockedSettlement(t, tc.name, func(t *testing.T) {
			b := newLateBench(t)
			head := int64(41)
			for i := 0; i < tc.losses; i++ {
				hash := string(rune('B' + i))
				got := b.broadcastAt(t, head, hash, tc.verdict)
				if strings.Count(got, "settle-semantic\n") != i+1 {
					t.Fatalf("expected one broadcast per window: %q", got)
				}
				r := savedSettlementReceipt(t, filepath.Dir(b.root))
				if r.UnknownBroadcast != (tc.verdict == "hashless") || r.DebitUntil != head+2 {
					t.Fatalf("unexpected broadcast receipt: %+v", r)
				}
				if got != b.broadcastAt(t, head+2, hash, tc.verdict) {
					t.Fatal("signed twice in the same window")
				}
				head += 4
				b.idx.height = head
				deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
			}
			got := b.broadcastAt(t, head, "F", "paid")
			if strings.Count(got, "settle-semantic\n") != tc.losses+1 {
				t.Fatalf("missing settlement in clean window: %q", got)
			}
			r := savedSettlementReceipt(t, filepath.Dir(b.root))
			if len(r.Reopenings) != 1 || r.Reopenings[0].Head != head || r.Reopenings[0].Code != nil {
				t.Fatalf("missing latest fee-free proof: %+v", r.Reopenings)
			}
			if more := b.broadcastAt(t, head+4, "F", "paid"); more != got {
				t.Fatal("signed again after success", more)
			}
		})
	}
}

func TestSettlementReopeningLimit(t *testing.T) {
	b := newLateBench(t)
	b.g.cfg.dayBudget = 125 // opening 101 + two failures at 7 + reserve 10
	for i, head := range []int64{41, 45, 49, 53} {
		hash := []string{"B", "C", "E", "D"}[i]
		got := b.broadcastAt(t, head, hash, "unknown")
		if strings.Count(got, "settle-semantic\n") != i+1 {
			t.Fatalf("fee-free window consumed a priced attempt: %q", got)
		}
		switch i {
		case 0:
			b.idx.settlement, b.idx.settlementCode = true, 11
		case 1, 3:
			b.idx.laterSettlementHeights = append(b.idx.laterSettlementHeights, head+2)
		}
	}
	got := b.broadcastAt(t, 57, "F", "paid")
	r := savedSettlementReceipt(t, filepath.Dir(b.root))
	if strings.Count(got, "settle-semantic\n") != 4 || r.Message != workloadbudget.SettlementLimitReached {
		t.Fatalf("missing terminal receipt after three indexed failures: %+v", r)
	}
}

// A deployed gateway could have already sealed the third fee-free window.
func TestLegacySettlementLimit(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupted_%t", interrupted), func(t *testing.T) {
			b := newLateBench(t)
			r := savedSettlementReceipt(t, filepath.Dir(b.root))
			r.Message = "private settlement reopening limit reached"
			r.DebitUntil = 51
			r.Reopenings = []workloadobs.SettlementReopening{
				{Hash: strings.Repeat("B", 64), Until: 43, Head: 45},
				{Hash: strings.Repeat("C", 64), Until: 47, Head: 49},
			}
			if interrupted {
				r.Retries = nil
			} else {
				r.Hashes = append(r.Hashes, strings.Repeat("D", 64))
				r.Retries = new(1)
			}
			body, err := json.Marshal(map[string]any{
				"workload": r, "model": r.Model, "dendra": map[string]string{"job_id": deliveryID},
				"choices": []completionChoice{{Message: choiceMessage{Content: "42"}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := storeReply(filepath.Join(b.root, deliveryID), workloadReply{200, body}); err != nil {
				t.Fatal(err)
			}
			if got := b.broadcastAt(t, 51, "E", "paid"); strings.Contains(got, "settle-semantic") {
				t.Fatal("resumed legacy receipt at its timeout", got)
			}
			if got := b.broadcastAt(t, 52, "E", "paid"); strings.Count(got, "settle-semantic\n") != 1 {
				t.Fatal("legacy fee-free limit still held", got)
			}
		})
	}
}

func TestSettlementHashIndexedForOtherJob(t *testing.T) {
	b := newLateBench(t)
	b.broadcastAt(t, 41, "B", "unknown")
	b.idx.settlement, b.idx.settlementJob = true, "different-job"
	b.idx.height = 44
	deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
	r := savedSettlementReceipt(t, filepath.Dir(b.root))
	if len(r.Reopenings) != 0 || !strings.HasPrefix(r.Message, "unconfirmed settlement broadcast:") {
		t.Fatal("declared an indexed hash absent", r)
	}
}

func TestInterruptedRetryAfterIndexedFailure(t *testing.T) {
	b := newLateBench(t)
	b.g.cfg.dayBudget = 118
	b.broadcastAt(t, 41, "B", "failed")
	b.idx.height, b.idx.settlement, b.idx.settlementCode = 44, true, 11
	deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
	r := savedSettlementReceipt(t, filepath.Dir(b.root))
	if len(r.Reopenings) != 1 {
		t.Fatal("missing initial reopening", r)
	}
	// The index now attributes the same fee to another job. Gross spend and
	// sequence stay unchanged at admission and under the signing lock.
	b.idx.settlementJob = "different-job"
	if _, err := b.g.payer.reserveSettlement(b.root, r, 46, nil); err == nil {
		t.Fatal("reserved against a missing indexed failure")
	}
	b.idx.settlementJob = ""
	reservation, err := b.g.payer.reserveSettlement(b.root, r, 46, nil)
	if err != nil || reservation.Calls != 2 {
		t.Fatal("lost the included gas slot", reservation, err)
	}
	m := &txMeter{workloadID: deliveryID, openUntil: r.OpenUntil, debitUntil: r.DebitUntil, primary: r.Miner,
		retryUntil: 46, reservation: &reservation, delivery: &privateDelivery{Model: r.Model, Answer: "42", Opening: r}}
	b.cliAt(t, "44", nil)
	_, until, err := b.g.payer.privateSigningDeadline("settle-semantic", m)
	if err != nil || until != 46 {
		t.Fatal("missing retry intent", until, err)
	}
	if err := m.persistSigningDeadline("settle-semantic", b.g.cfg.homeDir, until); err != nil {
		t.Fatal(err)
	}
	b.idx.settlementJob = "different-job"
	if err := b.g.payer.consumeWorkload(m, signerAddress, "settle-semantic", "100", until); err == nil {
		t.Fatal("signed against a missing indexed failure")
	}
	b.idx.settlementJob = ""
	if err := b.g.payer.consumeWorkload(m, signerAddress, "settle-semantic", "100", until); err != nil {
		t.Fatal(err)
	}
	b.idx.height = 47
	deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
	r = savedSettlementReceipt(t, filepath.Dir(b.root))
	if r.Interrupted || len(r.Reopenings) != 2 || r.Reopenings[0].Code == nil || *r.Reopenings[0].Code != 11 || r.Reopenings[1].Until != 46 {
		t.Fatal("crash lost the previous reopening or its fee", r)
	}
	// Crash again before the CLI is invoked in two more windows.
	for _, head := range []int64{47, 50} {
		reservation, err := b.g.payer.reserveSettlement(b.root, r, head+2, nil)
		if err != nil || reservation.Calls != 2 {
			t.Fatal("unsigned intent consumed a priced slot", reservation, err)
		}
		m.retryUntil, m.reservation, m.delivery.Opening = head+2, &reservation, r
		b.cliAt(t, fmt.Sprint(head), nil)
		_, until, err := b.g.payer.privateSigningDeadline("settle-semantic", m)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.persistSigningDeadline("settle-semantic", b.g.cfg.homeDir, until); err != nil {
			t.Fatal(err)
		}
		b.idx.height = head + 3
		deliveryRequest(t, b.g, "/internal/workload/reconcile", 0)
		r = savedSettlementReceipt(t, filepath.Dir(b.root))
		if len(r.Reopenings) != 2 || r.Reopenings[1].Head != b.idx.height || r.Reopenings[1].Code != nil {
			t.Fatal("missing proof after another unsigned intent", r)
		}
	}
	if ledger := b.broadcastAt(t, 53, "D", "paid"); strings.Count(ledger, "settle-semantic\n") != 2 {
		t.Fatal("could not finish the interrupted retry", ledger)
	}
}
