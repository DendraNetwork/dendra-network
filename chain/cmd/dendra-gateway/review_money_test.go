package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Benches of the money review of the free budget, each red on the code the review read and kept
// once fixed. A1
// (a fee above the reserve) is now bounded at the source: ledger_test.go::TestBoundedGas.

// A1 ter. Across midnight, what a question spent above its reservation counts in no day.
func TestArgentMidnightDropsTheExcess(t *testing.T) {
	b := newLedgerBench(t, 10_000, 1<<40)
	b.now = time.Date(2026, 11, 22, 23, 59, 50, 0, time.UTC)
	a := ask("q1", "a", 10, 9_000)
	if fail, _ := b.q.admit(a, wideLimits, balanceOf(1<<40)); fail != nil {
		t.Fatal(fail)
	}
	b.now = b.now.Add(20 * time.Second)
	b.q.release(a, 9_000+17_600, false)
	t.Logf("spent today %d after a question reserved yesterday at 9000 that spent 26600", b.q.spent)
	// Exactly the excess: less counts it in no day, more counts yesterday's reservation twice.
	if b.q.spent != 17_600 {
		t.Errorf("today counts %d udndr for a question reserved yesterday at 9000 that spent 26600; want the 17600 above the reservation", b.q.spent)
	}
}

// A2. A clock that steps back across midnight reopens a full budget, and stepping forward again
// reopens a second one for the same day: roll compares the days for inequality.
func TestArgentClockStepBackReopensTheDay(t *testing.T) {
	b := newLedgerBench(t, 10_000, 1<<40)
	b.now = time.Date(2026, 11, 23, 0, 0, 5, 0, time.UTC)
	q1 := ask("q1", "a", 10, 10_000)
	if fail, _ := b.q.admit(q1, wideLimits, balanceOf(1<<40)); fail != nil {
		t.Fatal(fail)
	}
	b.q.release(q1, 10_000, false)
	b.now = time.Date(2026, 11, 22, 23, 59, 58, 0, time.UTC) // NTP steps the clock back 7 s
	q2 := ask("q2", "b", 10, 10_000)
	fail2, _ := b.q.admit(q2, wideLimits, balanceOf(1<<40))
	if fail2 == nil {
		b.q.release(q2, 10_000, false)
	}
	b.now = time.Date(2026, 11, 23, 0, 0, 6, 0, time.UTC)
	q3 := ask("q3", "c", 10, 10_000)
	fail3, _ := b.q.admit(q3, wideLimits, balanceOf(1<<40))
	t.Logf("after the step back: %v ; back on 11-23: %v", fail2, fail3)
	if fail3 == nil {
		t.Errorf("2026-11-23 admitted a second full budget (10000 + 10000 on a budget of 10000) after a clock step of 7 s")
	}
}

// A3. The lock is taken only with the budget armed: a gateway without the budget (or a binary
// from before this diff) starts on the same quota file, and its save erases the ledger.
func TestArgentUnarmedGatewayOverwritesTheLedger(t *testing.T) {
	file := filepath.Join(t.TempDir(), "quota.json")
	if err := holdQuotaFile(file); err != nil {
		t.Fatal(err)
	}
	cfgB, err := loadConfig(envReader(map[string]string{"DENDRA_FREE_TIER": "1", "DENDRA_QUOTA_FILE": file}))
	if err != nil {
		t.Fatal(err)
	}
	gB := newGateway(cfgB, func(string, ...any) {})
	// Fixed: the free tier holds its quota file armed or not, so the unarmed gateway is refused
	// before it can save its own ledger over the armed one's.
	if code, _ := bootFreeBudget(cfgB, gB, func(string, ...any) {}); code == 0 {
		t.Errorf("an unarmed free tier starts on a quota file another gateway holds: its saves would erase the ledger")
	}
}

// A4. A transaction refused at simulation (`--gas auto`: nothing broadcast) is classified unknown,
// not (a): the whole reservation is spent. Two shapes: a message refused at simulation, and a
// sequence mismatch that outlasts the six attempts of txFrom (the key's transactions are not held
// until inclusion).
const argentSimScript = `#!/bin/sh
if [ "$1" = "query" ]; then echo "not found" >&2; exit 1; fi
if [ "$1 $2" = "keys show" ]; then echo "dendra1qqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq"; exit 0; fi
case "$GW_SIM" in
  sim) echo 'Error: rpc error: code = Unknown desc = failed to execute message; message index: 0: job not settleable: invalid request With gas wanted: 300000 and gas used: 61000 : unknown request' >&2; exit 1 ;;
  seq) echo 'Error: rpc error: code = Unknown desc = account sequence mismatch, expected 8, got 7: incorrect account sequence' >&2; exit 1 ;;
esac
`

func TestArgentSimulationRefusalIsSpent(t *testing.T) {
	for _, mode := range []string{"sim", "seq"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "dendrad"), []byte(argentSimScript), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("GW_SIM", mode)
			cfg := &config{chainRead: "cli", env: envReader(nil), gasPriceRaw: "0.0025udndr", gasReserve: 600}
			chain := newChainClient(cfg, func(string, ...any) {})
			chain.chainIDv = "dendra-mainnet"
			meter := &txMeter{}
			_, _ = chain.settleMetered("job1", 7, "gw", 7000, meter)
			recs := meter.records()
			open := txRecord{sub: "open-job", class: txIncludedOK, fee: 600}
			spent, _ := questionSpend(append([]txRecord{open}, recs...), 5000, 600, 5000+4*600)
			t.Logf("records %+v ; question spent %d (escrow 5000 + open-job 600 = 5600 really paid)", recs, spent)
			if len(recs) != 1 || recs[0].class == txUnknown {
				t.Errorf("a settlement refused before broadcast is %v: the question counts %d instead of 5600", recs, spent)
			}
		})
	}
}
