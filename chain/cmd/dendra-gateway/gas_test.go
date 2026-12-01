package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Bench of the gas of the gateway's transactions (gas.go). The mainnet's nodes refuse a
// transaction without a fee, so the gateway pays as the miner kit does, with the kit's grammar.
// The kit's package is internal: this bench reads its source and compares the pattern, the
// testnet id and the decimal bound with the gateway's copy, so that a change on one side alone
// fails here.

func TestGasPriceGrammar(t *testing.T) {
	for _, c := range []struct {
		chain, raw, want string
		refused          bool
	}{
		{"dendra-mainnet", "0.0025udndr", "0.0025udndr", false},
		{"dendra-mainnet", "1udndr", "1udndr", false},
		{"dendra-mainnet", "", "", true},
		{"dendra-mainnet", "0udndr", "", true},
		{"dendra-mainnet", "0.000udndr", "", true},
		{"dendra-mainnet", "0.0025stake", "", true},
		{"dendra-mainnet", "-1udndr", "", true},
		{"dendra-mainnet", "1e3udndr", "", true},
		{"dendra-mainnet", " 1udndr", "", true},
		{"dendra-mainnet", "0." + strings.Repeat("1", 19) + "udndr", "", true},
		{"dendra-mainnet", "0." + strings.Repeat("1", 18) + "udndr", "0." + strings.Repeat("1", 18) + "udndr", false},
		{"dendra-testnet", "", "", false},
		{"dendra-testnet", "0udndr", "", false},
		{"dendra-testnet", "0.0025udndr", "0.0025udndr", false},
		{"dendra-testnet", "abc", "", true},
	} {
		got, err := gasPrice(c.chain, c.raw)
		if c.refused != (err != nil) || got != c.want {
			t.Errorf("gasPrice(%q, %q) = %q, %v; want %q refused=%v", c.chain, c.raw, got, err, c.want, c.refused)
		}
		if err != nil && !errors.Is(err, errGasPrice) {
			t.Errorf("gasPrice(%q, %q): the refusal is not errGasPrice: %v", c.chain, c.raw, err)
		}
	}
}

// TestGasPriceMatchesTheKitSource reads the kit's GasPrice and its constants from its source.
func TestGasPriceMatchesTheKitSource(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "dendra-miner", "internal", "chaincli", "chain.go"))
	if err != nil {
		t.Fatalf("the kit's source cannot be read: %v", err)
	}
	src := string(raw)
	pattern := regexp.MustCompile("gasPricePattern = regexp.MustCompile\\(`([^`]+)`\\)").FindStringSubmatch(src)
	if pattern == nil || pattern[1] != gasPricePattern.String() {
		t.Errorf("the kit's pattern is %v, the gateway's %q", pattern, gasPricePattern.String())
	}
	testnet := regexp.MustCompile(`const testnetChainID = "([^"]+)"`).FindStringSubmatch(src)
	if testnet == nil || testnet[1] != gasTestnetChainID {
		t.Errorf("the kit's testnet id is %v, the gateway's %q", testnet, gasTestnetChainID)
	}
	bound := regexp.MustCompile(`len\(m\[3\]\) > ([0-9]+)`).FindStringSubmatch(src)
	if bound == nil || bound[1] != "18" || gasMaxDecimals != 18 {
		t.Errorf("the kit's decimal bound is %v, the gateway's %d", bound, gasMaxDecimals)
	}
	if !strings.Contains(src, `"--gas", "auto", "--gas-adjustment", "1.6"`) || !strings.Contains(src, `"--gas-prices", price`) {
		t.Error("the kit no longer pays with --gas auto --gas-adjustment 1.6 --gas-prices: compare gas.go::gasFlags with it again")
	}
	if !strings.Contains(src, `const GasPriceEnv = "`+gasPriceEnv+`"`) {
		t.Errorf("the kit's variable is no longer %s", gasPriceEnv)
	}
}

// TestGasFlagsOnTheTransactions: a chain other than the testnet carries a fee on both
// transactions, and a fee goes out only bounded by the reserve (G156 s12; the bounded form is
// TestGasReserveExactBound's): without a reserve, as without a price, nothing is sent and the
// open-job reads as not sent.
func TestGasFlagsOnTheTransactions(t *testing.T) {
	f := modelFixture(t, `{"params":{}}`)
	f.chain.chainIDv = "dendra-mainnet"
	f.cfg.gasPriceRaw = "0.0025udndr"
	before := &txMeter{}
	if _, isBefore := f.chain.openJobMetered("job1", 500, "payer", "", before).(*beforeEscrowError); !isBefore {
		t.Error("an open-job with a fee and no reserve must be refused before escrow")
	}
	if out, _ := f.chain.settle("job1", 7, "payer", 7000); out == nil || !strings.Contains(out.Reason, "nothing was sent") {
		t.Errorf("a settle with a fee and no reserve must report that nothing was sent: %+v", out)
	}
	if calls := f.calls("tx jobs"); len(calls) != 0 {
		t.Errorf("a fee with no reserve must never reach dendrad: %v", calls)
	}

	f.cfg.gasPriceRaw = ""
	meter := &txMeter{}
	err := f.chain.openJobMetered("job2", 500, "payer", "", meter)
	if _, before := err.(*beforeEscrowError); !before {
		t.Fatalf("an open-job without a gas price off the testnet: err=%v, want a refusal before escrow", err)
	}
	if recs := meter.records(); len(recs) != 1 || recs[0].class != txNotSent {
		t.Errorf("the refused open-job is recorded as %+v, want one not-sent record", recs)
	}
	if n := len(f.calls(openJobPrefix)); n != 0 {
		t.Errorf("open-job ran %d time(s), want none", n)
	}

	f.chain.chainIDv = gasTestnetChainID
	if err := f.chain.openJob("job3", 500, "payer", ""); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(openJobPrefix); len(calls) != 1 || strings.Contains(calls[0], "--gas") {
		t.Errorf("the testnet without a price sends no gas flag: %v", calls)
	}
}
