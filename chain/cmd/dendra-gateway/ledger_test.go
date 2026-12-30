package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Bench of the free budget's ledger (ledger.go) and of what one broadcast did (tx.go::txVerdict):
// the five outcomes of conception.md section 4, the four limits of an admission, a question
// across midnight, a stop with a question in flight, an unreadable ledger, and eight concurrent
// questions on the balance of one and a half.

const verdictScript = `#!/bin/sh
echo "$*" >> "$GW_LOG"
H=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
if [ "$1 $2" = "query tx" ]; then
  case "$GW_TX" in
    ok)      echo '{"txhash":"'$H'","height":"9","code":0,"tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"612"}]}}}}' ;;
    nofee)   echo '{"txhash":"'$H'","height":"9","code":0,"tx":{"auth_info":{}}}' ;;
    failed)  echo '{"txhash":"'$H'","height":"9","code":7,"raw_log":"job exists","tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"555"}]}}}}' ;;
    never)   echo "tx not found" >&2; exit 1 ;;
  esac
  exit 0
fi
if [ "$1 $2 $3" = "query jobs params" ]; then echo '{"params":{"enforce_model_registry":false}}'; exit 0; fi
if [ "$1 $2" = "keys show" ]; then
  if [ "$GW_TX" = "nokey" ]; then echo "Error: $3.info: key not found" >&2; exit 1; fi
  echo "dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"; exit 0
fi
case " $* " in *" --dry-run "*)
  # As client/context.go::GetFromFields: in simulation mode --from must be an address, not a key name.
  from=""; prev=""
  for a in "$@"; do if [ "$prev" = "--from" ]; then from="$a"; fi; prev="$a"; done
  case "$from" in
    dendra1*) ;;
    *) echo "Error: a valid bech32 address must be provided in simulation mode: decoding bech32 failed" >&2; exit 1 ;;
  esac
  # As client/tx/factory.go::getSimPK: --gas auto looks the key up by a name the dry run does not have.
  case " $* " in *" --gas auto "*) echo "Error: .info: key not found" >&2; exit 1 ;; esac
  case "$GW_TX" in
    simrefused) echo "${GW_SIM_REFUSAL:-Error: rpc error: code = Unknown desc = job already exists: unknown request}" >&2; exit 1 ;;
    dear)       echo 'gas estimate: 10000000' >&2 ;;
    noestimate) echo 'nothing to say' >&2 ;;
    *)          echo "gas estimate: ${GW_GAS:-91234}" >&2 ;;
  esac
  exit 0 ;;
esac
case "$GW_TX" in
  check)   echo '{"txhash":"'$H'","code":13,"codespace":"sdk","raw_log":"insufficient fee"}' ;;
  garbage) echo 'Error: post failed: EOF' >&2; exit 1 ;;
  *)       echo '{"txhash":"'$H'","code":0}' ;;
esac
`

func verdictFixture(t *testing.T, mode string) *chainClient {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(verdictScript), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GW_LOG", filepath.Join(dir, "argv.log"))
	t.Setenv("GW_TX", mode)
	cfg := &config{chainRead: "cli", env: envReader(nil), gasPriceRaw: "0.0025udndr", gasReserve: 2000}
	chain := newChainClient(cfg, func(string, ...any) {})
	chain.chainIDv = "dendra-mainnet"
	return chain
}

func TestTxVerdictOutcomes(t *testing.T) {
	for _, c := range []struct {
		mode  string
		class txClass
		fee   int64
	}{
		{"ok", txIncludedOK, 612},
		{"nofee", txIncludedOK, -1},
		{"failed", txIncludedFailed, 555},
		{"check", txCheckRefused, 0},
		{"garbage", txUnknown, -1},
		// The dry run never broadcasts (client/tx/tx.go::BroadcastTx returns after the estimate
		// under --dry-run): a refused simulation, an estimate that cannot be read and one whose
		// fee is above the reserve are refused before anything is signed.
		{"simrefused", txNotSent, 0},
		{"noestimate", txNotSent, 0},
		{"dear", txNotSent, 0},
		// The dry run names the key by its address (simulation mode has no keyring): a key whose
		// address cannot be read stops the transaction before anything is signed.
		{"nokey", txNotSent, 0},
	} {
		t.Run(c.mode, func(t *testing.T) {
			chain := verdictFixture(t, c.mode)
			meter := &txMeter{}
			_, _ = chain.settleMetered("job1", 7, "payer", 7000, meter)
			recs := meter.records()
			if len(recs) != 1 || recs[0].class != c.class || recs[0].fee != c.fee || recs[0].sub != "settle-semantic" {
				t.Errorf("records = %+v, want one %v with fee %d", recs, c.class, c.fee)
			}
		})
	}
}

// An open-job refused at the simulation is refused before the escrow, with the chain's reason; a
// settlement keeps the reason too.
func TestSimulationRefusal(t *testing.T) {
	chain := verdictFixture(t, "simrefused")
	meter := &txMeter{}
	err := chain.openJobMetered("job1", 1000, "payer", "", meter)
	var refusal *beforeEscrowError
	if !errors.As(err, &refusal) || !strings.Contains(fmt.Sprint(err), "job already exists") {
		t.Errorf("open-job refused at the simulation = %v, want before the escrow with the chain's reason", err)
	}
	if recs := meter.records(); len(recs) != 1 || recs[0].class != txNotSent || recs[0].sub != "open-job" {
		t.Errorf("records = %+v, want one open-job not sent", recs)
	}
	out, _ := chain.settleMetered("job1", 7, "payer", 7000, nil)
	if out == nil || !strings.Contains(out.Reason, "job already exists") {
		t.Errorf("settlement refused at the simulation = %+v, want the chain's reason", out)
	}
	logged, _ := os.ReadFile(os.Getenv("GW_LOG"))
	if strings.Contains(string(logged), "tx jobs open-job") && !strings.Contains(string(logged), "--dry-run") {
		t.Errorf("an open-job was sent without its dry run:\n%s", logged)
	}
	for _, line := range strings.Split(string(logged), "\n") {
		if strings.HasPrefix(line, "tx jobs") && !strings.Contains(line, "--dry-run") {
			t.Errorf("a broadcast after a refused simulation: %s", line)
		}
	}
}

// The broadcast after the dry run carries the estimated gas, fixed, so that its fee is that gas
// at the price and never more; the fee above the reserve is refused with its figures.
func TestBoundedGas(t *testing.T) {
	chain := verdictFixture(t, "ok")
	if _, err := chain.settleMetered("job1", 7, "payer", 7000, nil); err != nil {
		t.Fatal(err)
	}
	logged, _ := os.ReadFile(os.Getenv("GW_LOG"))
	var dry, sent []string
	for _, line := range strings.Split(string(logged), "\n") {
		if strings.HasPrefix(line, "tx jobs settle-semantic") {
			if strings.Contains(line, "--dry-run") {
				dry = append(dry, line)
			} else {
				sent = append(sent, line)
			}
		}
	}
	if len(dry) != 1 || !strings.Contains(dry[0], "--gas-adjustment 1.6 --gas-prices 0.0025udndr") || strings.Contains(dry[0], "--gas auto") ||
		!strings.Contains(dry[0], "--from dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq ") {
		t.Errorf("dry runs = %q, want one with the kit's gas flags, from the key's address", dry)
	}
	if len(sent) != 1 || !strings.Contains(sent[0], "--gas 91234 --gas-prices 0.0025udndr") || strings.Contains(sent[0], "auto") ||
		!strings.Contains(sent[0], "--from payer ") {
		t.Errorf("broadcasts = %q, want one with --gas 91234 fixed, signed by the key payer", sent)
	}
	// The address is read once per key, not once per transaction.
	if _, err := chain.settleMetered("job2", 7, "payer", 7000, nil); err != nil {
		t.Fatal(err)
	}
	logged, _ = os.ReadFile(os.Getenv("GW_LOG"))
	n := 0
	for _, line := range strings.Split(string(logged), "\n") {
		if strings.HasPrefix(line, "keys show ") && strings.HasSuffix(strings.TrimSpace(line), " payer") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the address of payer was read %d times for two transactions, want 1", n)
	}
	chain = verdictFixture(t, "dear")
	out, _ := chain.settleMetered("job1", 7, "payer", 7000, nil)
	if out == nil || !strings.Contains(out.Reason, "25000") || !strings.Contains(out.Reason, "2000") {
		t.Errorf("a fee above the reserve = %+v, want its figures", out)
	}
	for _, c := range []struct {
		gas   int64
		price string
		fee   int64
		ok    bool
	}{
		{91234, "0.0025udndr", 229, true},
		{100000, "0.01udndr", 1000, true},
		{1, "0.000000000000000001udndr", 1, true},
		{3, "2udndr", 6, true},
		{0, "0.01udndr", 0, false},
		{-1, "0.01udndr", 0, false},
		{1 << 62, "4udndr", 0, false},
		{10, "", 0, false},
		{10, "1.5stake", 0, false},
	} {
		fee, ok := gasFee(c.gas, c.price)
		if fee != c.fee || ok != c.ok {
			t.Errorf("gasFee(%d, %q) = %d %v, want %d %v", c.gas, c.price, fee, ok, c.fee, c.ok)
		}
	}
}

func TestTxFeeReading(t *testing.T) {
	h := strings.Repeat("A", 64)
	for _, c := range []struct {
		doc  string
		want int64
	}{
		{`{"txhash":"` + h + `","tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"10"},{"denom":"udndr","amount":"5"}]}}}}`, 15},
		{`{"txhash":"` + h + `","tx":{"authInfo":{"fee":{"amount":[]}}}}`, 0},
		{`{"txhash":"` + h + `","tx":{"auth_info":{"fee":{"amount":[{"denom":"stake","amount":"10"}]}}}}`, -1},
		{`{"txhash":"` + h + `","tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"-3"}]}}}}`, -1},
		{`{"txhash":"` + h + `","tx":{"auth_info":{"fee":{"amount":[{"denom":"udndr","amount":"1.5"}]}}}}`, -1},
		{`{"txhash":"` + h + `","tx":{"auth_info":{"fee":{}}}}`, -1},
		{`{"txhash":"` + h + `"}`, -1},
	} {
		if got := txFeeUdndr(parseTxDoc(c.doc)); got != c.want {
			t.Errorf("fee of %s = %d, want %d", c.doc, got, c.want)
		}
	}
}

func TestQuestionSpendOutcomes(t *testing.T) {
	const escrow, reserve, reservation = 5000, 600, 7400
	rec := func(sub string, class txClass, fee int64) txRecord { return txRecord{sub: sub, class: class, fee: fee} }
	for _, c := range []struct {
		name  string
		recs  []txRecord
		spent int64
		paid  bool
	}{
		{"(a) nothing sent", []txRecord{rec("open-job", txNotSent, 0)}, 0, false},
		{"(a) no record at all", nil, 0, false},
		{"(b) refused at CheckTx", []txRecord{rec("open-job", txCheckRefused, 0)}, 0, false},
		{"(c) open-job included and failed", []txRecord{rec("open-job", txIncludedFailed, 555)}, 555, true},
		{"(c) its fee unread", []txRecord{rec("open-job", txIncludedFailed, -1)}, reserve, true},
		{"(d) served and settled", []txRecord{rec("open-job", txIncludedOK, 612), rec("settle-semantic", txIncludedOK, 400)}, escrow + 612 + 400, true},
		{"(d) settlements that failed pay their fees", []txRecord{rec("open-job", txIncludedOK, 612),
			rec("settle-semantic", txIncludedFailed, 400), rec("settle-semantic", txCheckRefused, 0), rec("settle-semantic", txIncludedOK, -1)},
			escrow + 612 + 400 + reserve, true},
		{"(e) open-job unknown", []txRecord{rec("open-job", txUnknown, -1)}, reservation, true},
		{"(e) a settlement unknown", []txRecord{rec("open-job", txIncludedOK, 612), rec("settle-semantic", txUnknown, -1)}, reservation, true},
		{"(e) unknowns above the reservation", []txRecord{rec("open-job", txIncludedOK, 612), rec("settle-semantic", txUnknown, -1),
			rec("settle-semantic", txUnknown, -1), rec("settle-semantic", txUnknown, -1)}, escrow + 612 + 3*reserve, true},
		{"(e) open-job unknown, then a settlement", []txRecord{rec("open-job", txUnknown, -1), rec("settle-semantic", txIncludedOK, 400)}, reservation, true},
		{"(e) an unknown class", []txRecord{rec("open-job", txClass(99), 0)}, reservation, true},
	} {
		spent, paid := questionSpend(c.recs, escrow, reserve, reservation)
		if spent != c.spent || paid != c.paid {
			t.Errorf("%s: spent %d paid %v, want %d %v", c.name, spent, paid, c.spent, c.paid)
		}
	}
}

// ledgerBench is a quota state on a file, with a clock the case moves.
type ledgerBench struct {
	q    *quotaState
	file string
	now  time.Time
}

func newLedgerBench(t *testing.T, budget, tokIP int64) *ledgerBench {
	t.Helper()
	b := &ledgerBench{file: filepath.Join(t.TempDir(), "quota.json"), now: time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)}
	b.q = b.reopen()
	b.q.budgetDay, b.q.freeIP = budget, tokIP
	return b
}

func (b *ledgerBench) reopen() *quotaState {
	q := newQuotaState(b.file, 1<<40, 1<<40, func(string, ...any) {})
	q.now = func() time.Time { return b.now }
	if b.q != nil {
		q.budgetDay, q.freeIP = b.q.budgetDay, b.q.freeIP
	}
	return q
}

var wideLimits = freeLimits{maxInflight: 100, maxInflightIP: 100}

func balanceOf(v int64) func() (int64, error) { return func() (int64, error) { return v, nil } }

func ask(id, bucket string, tokens, udndr int64) questionAsk {
	return questionAsk{id: id, buckets: []string{"ip:" + bucket, "tok:" + id}, tokens: tokens, udndr: udndr}
}

func wantFail(t *testing.T, fail *failureMark, status int, code string) {
	t.Helper()
	if fail == nil || fail.http != status || fail.code != code {
		t.Errorf("refusal = %+v, want %d %s", fail, status, code)
	}
}

func TestLedgerAdmissionLimits(t *testing.T) {
	t.Run("the day's budget counts the spent and the reservations of the day", func(t *testing.T) {
		b := newLedgerBench(t, 10_000, 1<<40)
		if fail, _ := b.q.admit(ask("q1", "a", 10, 6_000), wideLimits, balanceOf(1<<40)); fail != nil {
			t.Fatal(fail)
		}
		fail, _ := b.q.admit(ask("q2", "b", 10, 4_001), wideLimits, balanceOf(1<<40))
		wantFail(t, fail, 429, "free_budget_daily")
		if fail, _ := b.q.admit(ask("q3", "b", 10, 4_000), wideLimits, balanceOf(1<<40)); fail != nil {
			t.Errorf("a question that fits the day exactly is refused: %+v", fail)
		}
		b.q.release(ask("q1", "a", 10, 6_000), 5_000, false)
		b.q.release(ask("q3", "b", 10, 4_000), 4_000, false)
		fail, _ = b.q.admit(ask("q4", "c", 10, 1_001), wideLimits, balanceOf(1<<40))
		wantFail(t, fail, 429, "free_budget_daily")
		if fail, _ := b.q.admit(ask("q5", "c", 10, 1_000), wideLimits, balanceOf(1<<40)); fail != nil {
			t.Errorf("the rest of the day is refused: %+v", fail)
		}
	})
	t.Run("the balance less every reservation in flight", func(t *testing.T) {
		b := newLedgerBench(t, 1<<40, 1<<40)
		if fail, _ := b.q.admit(ask("q1", "a", 10, 6_000), wideLimits, balanceOf(10_000)); fail != nil {
			t.Fatal(fail)
		}
		fail, _ := b.q.admit(ask("q2", "b", 10, 4_001), wideLimits, balanceOf(10_000))
		wantFail(t, fail, 503, "free_budget_empty")
		fail, _ = b.q.admit(ask("q3", "b", 10, 1), wideLimits, func() (int64, error) { return 0, fmt.Errorf("node down") })
		wantFail(t, fail, 503, "free_budget_empty")
	})
	t.Run("the questions in flight, in all and per bucket", func(t *testing.T) {
		b := newLedgerBench(t, 1<<40, 1<<40)
		lim := freeLimits{maxInflight: 3, maxInflightIP: 2}
		for _, id := range []string{"q1", "q2"} {
			if fail, _ := b.q.admit(questionAsk{id: id, buckets: []string{"ip:a"}, tokens: 1, udndr: 1}, lim, balanceOf(1<<40)); fail != nil {
				t.Fatal(fail)
			}
		}
		fail, _ := b.q.admit(questionAsk{id: "q3", buckets: []string{"ip:a"}, tokens: 1, udndr: 1}, lim, balanceOf(1<<40))
		wantFail(t, fail, 503, "free_busy")
		if fail, _ := b.q.admit(questionAsk{id: "q4", buckets: []string{"ip:b"}, tokens: 1, udndr: 1}, lim, balanceOf(1<<40)); fail != nil {
			t.Fatal(fail)
		}
		fail, _ = b.q.admit(questionAsk{id: "q5", buckets: []string{"ip:c"}, tokens: 1, udndr: 1}, lim, balanceOf(1<<40))
		wantFail(t, fail, 503, "free_busy")
		b.q.release(questionAsk{id: "q1", buckets: []string{"ip:a"}, tokens: 1, udndr: 1}, 1, false)
		if fail, _ := b.q.admit(questionAsk{id: "q6", buckets: []string{"ip:a"}, tokens: 1, udndr: 1}, lim, balanceOf(1<<40)); fail != nil {
			t.Errorf("a released slot is not given back: %+v", fail)
		}
	})
	t.Run("a bucket stops at its paid tokens, one-line questions or not", func(t *testing.T) {
		b := newLedgerBench(t, 1<<40, 100_000)
		served := 0
		for i := 0; i < 100; i++ {
			a := questionAsk{id: fmt.Sprintf("q%d", i), buckets: []string{"ip:a"}, tokens: 3 + 2048, udndr: 1}
			fail, _ := b.q.admit(a, wideLimits, balanceOf(1<<40))
			if fail != nil {
				wantFail(t, fail, 429, "quota_exhausted")
				break
			}
			b.q.release(a, 1, false) // paid: the tokens are never handed back
			served++
		}
		if served != 100_000/(3+2048) {
			t.Errorf("the bucket served %d one-line questions, want %d", served, 100_000/(3+2048))
		}
	})
	t.Run("a question that paid nothing gets its tokens back", func(t *testing.T) {
		b := newLedgerBench(t, 1<<40, 4_000)
		a := questionAsk{id: "q1", buckets: []string{"ip:a"}, tokens: 3_000, udndr: 1}
		for i := 0; i < 3; i++ {
			if fail, _ := b.q.admit(a, wideLimits, balanceOf(1<<40)); fail != nil {
				t.Fatalf("attempt %d: %+v", i, fail)
			}
			b.q.release(a, 0, true)
		}
		if b.q.ip["ip:a"] != 0 || b.q.spent != 0 {
			t.Errorf("after three unpaid questions: tokens %d spent %d, want 0 0", b.q.ip["ip:a"], b.q.spent)
		}
	})
}

func TestLedgerAcrossMidnight(t *testing.T) {
	b := newLedgerBench(t, 10_000, 1<<40)
	b.now = time.Date(2026, 11, 22, 23, 59, 50, 0, time.UTC)
	a := ask("q1", "a", 10, 9_000)
	if fail, _ := b.q.admit(a, wideLimits, balanceOf(9_000)); fail != nil {
		t.Fatal(fail)
	}
	b.now = b.now.Add(20 * time.Second) // the next UTC day
	// The new day's budget is whole, but the balance is still held by the reservation.
	fail, _ := b.q.admit(ask("q2", "b", 10, 1_000), wideLimits, balanceOf(9_000))
	wantFail(t, fail, 503, "free_budget_empty")
	b.q.release(a, 9_000, false)
	if b.q.spent != 0 {
		t.Errorf("a question reserved yesterday counts %d in today's spend, want 0", b.q.spent)
	}
	if fail, _ := b.q.admit(ask("q3", "b", 10, 10_000), wideLimits, balanceOf(1<<40)); fail != nil {
		t.Errorf("the new day's budget is not whole: %+v", fail)
	}
}

func TestLedgerSurvivesARestart(t *testing.T) {
	b := newLedgerBench(t, 10_000, 1<<40)
	if fail, _ := b.q.admit(ask("q1", "a", 10, 3_000), wideLimits, balanceOf(1<<40)); fail != nil {
		t.Fatal(fail)
	}
	b.q.release(ask("q1", "a", 10, 3_000), 2_500, false)
	if fail, _ := b.q.admit(ask("q2", "a", 10, 4_000), wideLimits, balanceOf(1<<40)); fail != nil {
		t.Fatal(fail)
	}
	// The process stops with q2 in flight: at the next start its whole reservation is spent.
	q := b.reopen()
	q.load()
	if q.spent != 6_500 || len(q.inflight) != 0 {
		t.Errorf("after the restart: spent %d, in flight %v; want 6500 and none", q.spent, q.inflight)
	}
	fail, _ := q.admit(ask("q3", "b", 10, 3_501), wideLimits, balanceOf(1<<40))
	wantFail(t, fail, 429, "free_budget_daily")
}

func TestLedgerUnreadableFileCloses(t *testing.T) {
	for name, doc := range map[string]string{
		"spent negative":      `{"day":"2026-11-22","glob":0,"ip":{},"open":{},"spent_udndr":-1}`,
		"spent decimal":       `{"day":"2026-11-22","glob":0,"ip":{},"open":{},"spent_udndr":1.5}`,
		"spent a string":      `{"day":"2026-11-22","glob":0,"ip":{},"open":{},"spent_udndr":"1"}`,
		"in flight, bad day":  `{"day":"2026-11-22","glob":0,"ip":{},"open":{},"inflight":{"q":{"day":"2026-13-01","udndr":5}}}`,
		"in flight, zero":     `{"day":"2026-11-22","glob":0,"ip":{},"open":{},"inflight":{"q":{"day":"2026-11-22","udndr":0}}}`,
		"in flight, decimal":  `{"day":"2026-11-22","glob":0,"ip":{},"open":{},"inflight":{"q":{"day":"2026-11-22","udndr":2.5}}}`,
		"issued negative":     `{"day":"2026-11-22","glob":0,"ip":{},"open":{},"issued":{"b:x":-1}}`,
		"not a ledger at all": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			b := newLedgerBench(t, 10_000, 1<<40)
			if err := os.WriteFile(b.file, []byte(doc), 0600); err != nil {
				t.Fatal(err)
			}
			q := b.reopen()
			q.load()
			fail, _ := q.admit(ask("q1", "a", 1, 1), wideLimits, balanceOf(1<<40))
			wantFail(t, fail, 429, "free_budget_daily")
		})
	}
	t.Run("a file of an older gateway, without the ledger, opens", func(t *testing.T) {
		b := newLedgerBench(t, 10_000, 1<<40)
		os.WriteFile(b.file, []byte(`{"day":"2026-11-22","glob":0,"ip":{},"open":{}}`), 0600)
		q := b.reopen()
		q.load()
		if fail, _ := q.admit(ask("q1", "a", 1, 1), wideLimits, balanceOf(1<<40)); fail != nil {
			t.Errorf("an older file closes the budget: %+v", fail)
		}
	})
}

func TestLedgerReservationIsOnDiskBeforeTheQuestion(t *testing.T) {
	b := newLedgerBench(t, 10_000, 1<<40)
	if fail, _ := b.q.admit(ask("q1", "a", 10, 3_000), wideLimits, balanceOf(1<<40)); fail != nil {
		t.Fatal(fail)
	}
	raw, err := os.ReadFile(b.file)
	if err != nil {
		t.Fatal(err)
	}
	var doc quotaFileDoc
	if json.Unmarshal(raw, &doc) != nil || doc.Inflight["q1"].Udndr != 3_000 {
		t.Errorf("the reservation is not on disk: %s", raw)
	}
	// A ledger that cannot be written serves nothing.
	b.q.file = filepath.Join(b.file, "not-a-dir", "quota.json")
	fail, _ := b.q.admit(ask("q2", "b", 10, 1), wideLimits, balanceOf(1<<40))
	wantFail(t, fail, 503, "quota_unavailable")
	if _, held := b.q.inflight["q2"]; held {
		t.Error("a reservation that was not saved stays in flight")
	}
}

// TestLedgerConcurrentQuestionsOnOneAndAHalf: eight questions at once on a balance of one and a
// half: one is admitted, seven are refused with 503 free_budget_empty.
func TestLedgerConcurrentQuestionsOnOneAndAHalf(t *testing.T) {
	b := newLedgerBench(t, 1<<40, 1<<40)
	const reservation = 7_400
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted, refused := 0, 0
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			fail, _ := b.q.admit(ask(fmt.Sprintf("q%d", i), fmt.Sprintf("b%d", i), 10, reservation), wideLimits, func() (int64, error) {
				time.Sleep(2 * time.Millisecond) // a read of the node takes time
				return reservation * 3 / 2, nil
			})
			mu.Lock()
			defer mu.Unlock()
			if fail == nil {
				admitted++
			} else if fail.http == 503 && fail.code == "free_budget_empty" {
				refused++
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if admitted != 1 || refused != 7 {
		t.Errorf("admitted %d, refused %d; want 1 and 7", admitted, refused)
	}
}

func TestTrialIssuanceCounters(t *testing.T) {
	b := newLedgerBench(t, 1<<40, 1<<40)
	keys, caps := []string{"b:v6:2001:db8::/64", "n:v6:2001:db8::/48"}, []int64{2, 3}
	first, second := b.q.issue(keys, caps), b.q.issue(keys, caps)
	if !first || !second {
		t.Fatal("the first two tokens are refused")
	}
	if b.q.issue(keys, caps) {
		t.Error("a third token of the bucket is issued")
	}
	other := []string{"b:v6:2001:db8:0:1::/64", "n:v6:2001:db8::/48"}
	if !b.q.issue(other, caps) {
		t.Error("another /64 of the /48 is refused before the /48 is at its cap")
	}
	if b.q.issue([]string{"b:v6:2001:db8:0:2::/64", "n:v6:2001:db8::/48"}, caps) {
		t.Error("the /48 issued past its cap")
	}
	b.now = b.now.Add(24 * time.Hour)
	if !b.q.issue(keys, caps) {
		t.Error("the counters do not reset with the UTC day")
	}
}
