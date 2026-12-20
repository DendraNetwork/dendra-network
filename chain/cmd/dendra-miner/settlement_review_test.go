package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettlementUnprofitableJobsDoNotStarveLaterJobs(t *testing.T) {
	m, sent := settlementFixture(t, `
for arg in "$@"; do last="$arg"; done
case "$*" in
  "query jobs list-job"*) printf '{"job":['; i=1; while [ $i -le 20 ]; do printf '{"job_id":"a%02d","state":"open"},' $i; i=$((i+1)); done; printf '{"job_id":"z99","state":"open"}]}'; exit ;;
  "query jobs get-job"*) fee=390; if [ "$last" = z99 ] || [ -f "$MINER_WORLD/profitable" ]; then fee=10000; fi
    printf '{"job":{"job_id":"%s","state":"open","fee":"%s"}}' "$last" "$fee"; exit ;;
  "query jobs get-commit"*) printf '{"commit":{"job_id":"%s","creator":"dendra1operator","result_commit":"`+deliveryHash+`"}}' "$last"; exit ;;
esac`)
	now := time.Now()
	log := stderrOf(t, func() {
		for turn := 0; turn <= 5; turn++ {
			m.settleAnswers(now.Add(time.Duration(turn) * settlementPoll))
			if turn == 2 {
				b, _ := os.ReadFile(sent)
				if string(b) != "z99\n" {
					t.Errorf("after one minute, broadcasts = %q, want z99", b)
				}
			}
		}
		dry, err := os.ReadFile(filepath.Join(m.dir, "dryargs"))
		if err != nil {
			t.Error(err)
		}
		if n := strings.Count(string(dry), "\n"); n != 21 {
			t.Errorf("simulations in six turns = %d, want 21", n)
		}
		for turn := 0; turn < 3; turn++ {
			m.settleAnswers(now.Add(2*time.Hour + time.Duration(turn)*settlementPoll))
		}
	})
	for _, want := range []string{"job a01 settlement:", "300 udndr", "294 udndr", "wait for a lower fee"} {
		if !strings.Contains(log, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Count(log, "job a01 settlement:") != 1 {
		t.Error("expected one refusal for a01")
	}
	if err := os.WriteFile(filepath.Join(m.dir, "profitable"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	m.settleAnswers(now.Add(4 * time.Hour))
	if callCount(t, sent) != 2 {
		t.Error("did not reconsider the newly profitable jobs")
	}
}

func TestSettlementReportsExistingMarkerOnce(t *testing.T) {
	m, sent := settlementFixture(t, "")
	marker := settlementMarker(m.dir, "dendra", m.id, "w123")
	if err := claimSettlement(marker); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(marker)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	log := stderrOf(t, func() { m.settleAnswers(now); m.settleAnswers(now.Add(settlementPoll)) })
	for _, want := range []string{"w123", marker, info.ModTime().UTC().Format(time.RFC3339Nano), "check", "remove"} {
		if strings.Count(log, want) != 1 {
			t.Errorf("want %q once in %q", want, log)
		}
	}
	if callCount(t, sent) != 0 {
		t.Fatal("broadcast despite an existing marker")
	}
}

func TestSettlementFeeRefusalGuidance(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         []string
	}{
		{"check fee", `"tx jobs settle-semantic"*"--dry-run"*) ;;
  "tx jobs settle-semantic"*) echo '{"code":13,"codespace":"sdk","txhash":"` + deliveryHash + `","raw_log":"insufficient fees; got: 300udndr required: 600udndr: insufficient fee"}'; exit ;;`, []string{"600udndr", "code 13"}},
		{"simulation fee", `"tx jobs settle-semantic"*"--dry-run"*) echo 'insufficient fees; got: 500udndr required: 1000udndr' >&2; exit 1 ;;`, []string{"1000udndr", "simulation"}},
		{"simulation funds", `"tx jobs settle-semantic"*"--dry-run"*) echo 'insufficient funds' >&2; exit 1 ;;`, []string{"500 udndr", "fund the signing account"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := settlementFixture(t, "case \"$*\" in\n"+tc.script+"\nesac")
			now := time.Now()
			log := stderrOf(t, func() { m.settleAnswers(now) })
			for _, want := range append(tc.want, "0.0025udndr", "DENDRA_MIN_GAS_PRICES", "check") {
				if !strings.Contains(log, want) {
					t.Errorf("missing %q in %q", want, log)
				}
			}
		})
	}
}

func TestSettlementRepeatedSimulationRefusalPauses(t *testing.T) {
	m, sent := settlementFixture(t, `
for arg in "$@"; do last="$arg"; done
case "$*" in
  "query jobs list-job"*) echo '{"job":[{"job_id":"a","state":"open"},{"job_id":"b","state":"open"},{"job_id":"c","state":"open"}]}'; exit ;;
  "query jobs get-job"*) printf '{"job":{"job_id":"%s","state":"open","fee":"10000"}}' "$last"; exit ;;
  "query jobs get-commit"*) printf '{"commit":{"job_id":"%s","creator":"dendra1operator","result_commit":"`+deliveryHash+`"}}' "$last"; exit ;;
  "tx jobs settle-semantic"*"--dry-run"*) echo fail >> "$MINER_WORLD/dryargs"; echo 'node unavailable' >&2; exit 1 ;;
esac`)
	now := time.Now()
	m.settleAnswers(now)
	m.settleAnswers(now.Add(settlementPoll))
	if n := callCount(t, filepath.Join(m.dir, "dryargs")); n > 2 || n == 0 || callCount(t, sent) != 0 || !m.settlements.pause.After(now.Add(settlementPoll)) {
		t.Fatalf("%d simulations, next check at %v", n, m.settlements.pause)
	}
}

func TestSettlementReadsDeliveredFee(t *testing.T) {
	for _, tc := range []struct{ name, hash, height, code, denom, amount, want string }{
		{"delivered", deliveryHash, "432", "0", "udndr", "287", "fee 287 udndr"},
		{"raced", deliveryHash, "432", "18", "udndr", "274", "fee 274 udndr"},
		{"wrong hash", strings.Repeat("0", 64), "432", "18", "udndr", "274", ""},
		{"no height", deliveryHash, "0", "18", "udndr", "274", ""},
		{"bad code", deliveryHash, "432", "null", "udndr", "274", ""},
		{"wrong coin", deliveryHash, "432", "18", "other", "274", "fee unknown"},
		{"zero fee", deliveryHash, "432", "18", "udndr", "0", "fee unknown"},
		{"above cap", deliveryHash, "432", "18", "udndr", "2501", "fee unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, sent := settlementFixture(t, fmt.Sprintf(`
case "$*" in
  "query tx %s"*) echo '{"txhash":"%s","height":"%s","code":%s,"tx":{"auth_info":{"fee":{"amount":[{"denom":"%s","amount":"%s"}]}}}}'; exit ;;
esac`, deliveryHash, tc.hash, tc.height, tc.code, tc.denom, tc.amount))
			now := time.Now()
			admission := stderrOf(t, func() { m.settleAnswers(now) })
			if !strings.Contains(admission, "admitted "+deliveryHash) {
				t.Errorf("missing hash for reconciliation after restart in %q", admission)
			}
			log := stderrOf(t, func() {
				m.settleAnswers(now.Add(settlementPoll))
				m.settleAnswers(now.Add(2 * time.Minute))
				m.settleAnswers(now.Add(3 * time.Minute))
			})
			if tc.want != "" {
				for _, want := range []string{"w123", deliveryHash, "height 432", "delivered code " + tc.code, tc.want} {
					if !strings.Contains(log, want) {
						t.Errorf("want %q in %q", want, log)
					}
				}
			} else if strings.Contains(log, "delivered code") || strings.Count(log, "inclusion unknown") != 1 {
				t.Errorf("unverified delivery in %q", log)
			}
			b, err := os.ReadFile(filepath.Join(m.dir, "settlement-budget.json"))
			if err != nil || !strings.Contains(string(b), `"fee":300`) || callCount(t, sent) != 1 {
				t.Fatalf("reservation %s, error %v", b, err)
			}
		})
	}
}

func TestSettlementPausesWhileNodeStatusIsUnavailable(t *testing.T) {
	m, sent := settlementFixture(t, `
case "$*" in
  status*) echo down >> "$MINER_WORLD/checks"; exit 1 ;;
esac`)
	now := time.Now()
	for turn := 0; turn <= 2; turn++ {
		m.settleAnswers(now.Add(time.Duration(turn) * settlementPoll))
	}
	if checks := callCount(t, filepath.Join(m.dir, "checks")); checks != 2 || callCount(t, sent) != 0 || !m.settlements.pause.Equal(now.Add(6*settlementPoll)) {
		t.Errorf("status queries = %d, pause until %v", checks, m.settlements.pause)
	}
}
