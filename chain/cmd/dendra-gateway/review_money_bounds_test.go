package main

// Benches of the money bounds of tx.go and gas.go at their exact values, added after a review found
// that a change to `cost > 2*gasReserve` survived every test, since no test played a fee at the
// reserve. Every test asserts the safe behaviour: a failure is a finding.

import (
	"os"
	"strings"
	"testing"
)

// The reserve bounds the fee inclusively: a fee equal to DENDRA_GAS_RESERVE_UDNDR is sent, with the
// estimated gas fixed; one udndr more, whether exact or from rounding up, and a fee beyond int64
// are refused before anything is signed (tx.go::chainClient.txFrom). The fixture's reserve is
// 2000 udndr (ledger_test.go::verdictFixture).
func TestGasReserveExactBound(t *testing.T) {
	for _, c := range []struct {
		name, gas, price string
		sent             bool
	}{
		{"fee equal to the reserve", "800000", "0.0025udndr", true},          // 2000 udndr
		{"fee one above the reserve", "800400", "0.0025udndr", false},        // 2001 udndr
		{"fee rounded up above the reserve", "800001", "0.0025udndr", false}, // 2000.0025, paid 2001
		{"fee beyond int64", "999999999999999999", "10udndr", false},         // about 1e19 udndr
	} {
		t.Run(c.name, func(t *testing.T) {
			chain := verdictFixture(t, "ok")
			t.Setenv("GW_GAS", c.gas)
			chain.cfg.gasPriceRaw = c.price
			meter := &txMeter{}
			out, _ := chain.settleMetered("job1", 7, "payer", 7000, meter)
			logged, _ := os.ReadFile(os.Getenv("GW_LOG"))
			var sent []string
			for _, line := range strings.Split(string(logged), "\n") {
				if strings.HasPrefix(line, "tx jobs settle-semantic") && !strings.Contains(line, "--dry-run") {
					sent = append(sent, line)
				}
			}
			recs := meter.records()
			if c.sent {
				if len(sent) != 1 || !strings.Contains(sent[0], "--gas "+c.gas+" --gas-prices "+c.price+" ") ||
					len(recs) != 1 || recs[0].class != txIncludedOK {
					t.Errorf("gas %s at %s: broadcasts %q, records %+v; want one broadcast with that gas fixed, included",
						c.gas, c.price, sent, recs)
				}
				return
			}
			if len(sent) != 0 || len(recs) != 1 || recs[0].class != txNotSent || out == nil ||
				!strings.Contains(out.Reason, "nothing was sent") {
				t.Errorf("gas %s at %s: broadcasts %q, records %+v, outcome %+v; want nothing sent, with the reason",
					c.gas, c.price, sent, recs, out)
			}
		})
	}
}

// The fee at the bound and around it, and the zero price, which gasFee never turns into a free
// transaction.
func TestGasFeeAtTheBound(t *testing.T) {
	for _, c := range []struct {
		gas   int64
		price string
		fee   int64
		ok    bool
	}{
		{800000, "0.0025udndr", 2000, true},
		{800001, "0.0025udndr", 2001, true},
		{800400, "0.0025udndr", 2001, true},
		{10, "0udndr", 0, false},
		{10, "0.000udndr", 0, false},
	} {
		if fee, ok := gasFee(c.gas, c.price); fee != c.fee || ok != c.ok {
			t.Errorf("gasFee(%d, %q) = %d %v, want %d %v", c.gas, c.price, fee, ok, c.fee, c.ok)
		}
	}
}

// The estimate read from a dry run: the last line counts, and zero, a 19-digit number or a line with
// anything after the number is no estimate.
func TestGasEstimateReading(t *testing.T) {
	for _, c := range []struct {
		out string
		n   int64
		ok  bool
	}{
		{"gas estimate: 5\n", 5, true},
		{"gas estimate: 7\ngas estimate: 9\n", 9, true},
		{"gas estimate: 0\n", 0, false},
		{"gas estimate: 1234567890123456789\n", 0, false},
		{"gas estimate: 12 extra\n", 0, false},
		{"nothing to say\n", 0, false},
	} {
		if n, ok := gasEstimate(c.out); (ok && n != c.n) || ok != c.ok {
			t.Errorf("gasEstimate(%q) = %d %v, want %d %v", c.out, n, ok, c.n, c.ok)
		}
	}
}

// On the running testnet without a price there is no fee to bound: a reserve set there leaves the
// transaction as the kit sends it, with no dry run and no gas flag (tx.go::chainClient.txFrom,
// `bounded` needs both a price and a reserve).
func TestTestnetWithoutPriceIsNotBounded(t *testing.T) {
	chain := verdictFixture(t, "ok")
	chain.chainIDv = "dendra-testnet"
	chain.cfg.gasPriceRaw = ""
	meter := &txMeter{}
	if _, err := chain.settleMetered("job1", 7, "payer", 7000, meter); err != nil {
		t.Fatal(err)
	}
	logged, _ := os.ReadFile(os.Getenv("GW_LOG"))
	var tx []string
	for _, line := range strings.Split(string(logged), "\n") {
		if strings.HasPrefix(line, "tx jobs settle-semantic") {
			tx = append(tx, line)
		}
	}
	if recs := meter.records(); len(tx) != 1 || strings.Contains(tx[0], "--dry-run") || strings.Contains(tx[0], "--gas") ||
		len(recs) != 1 || recs[0].class != txIncludedOK {
		t.Errorf("testnet without a price, reserve set: transactions %q, records %+v; want one broadcast without gas flags", tx, recs)
	}
}
