package main

// Benches of what must hold before the free chat opens (G156: suites s12 and s2 of the chat-gratuit
// worksite). Each one was red on the tree before its fix.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// s12: a fee is never sent without the reserve that bounds it, in paid mode as in free mode. A gas
// price means a fee; with it, DENDRA_GAS_RESERVE_UDNDR is required above zero whatever the tier
// (main.go::checkBoot), and the testnet without a price, which sends no fee, needs none.
func TestOpeningReserveRequiredWithAPrice(t *testing.T) {
	base := map[string]string{"DENDRA_GW_HOST": "127.0.0.1", "DENDRA_FREE_TIER": "0", "DENDRA_CHAIN_READ": "cli"}
	for _, c := range []struct {
		name    string
		over    map[string]string
		refused bool
	}{
		{"paid mode, a price, no reserve", map[string]string{"DENDRA_MIN_GAS_PRICES": "0.0025udndr"}, true},
		{"paid mode, a price, an empty reserve", map[string]string{"DENDRA_MIN_GAS_PRICES": "0.0025udndr", "DENDRA_GAS_RESERVE_UDNDR": ""}, true},
		{"paid mode, a price, a zero reserve", map[string]string{"DENDRA_MIN_GAS_PRICES": "0.0025udndr", "DENDRA_GAS_RESERVE_UDNDR": "0"}, true},
		{"paid mode, a price, a negative reserve", map[string]string{"DENDRA_MIN_GAS_PRICES": "0.0025udndr", "DENDRA_GAS_RESERVE_UDNDR": "-1"}, true},
		{"paid mode, a price, a reserve", map[string]string{"DENDRA_MIN_GAS_PRICES": "0.0025udndr", "DENDRA_GAS_RESERVE_UDNDR": "6306"}, false},
		{"paid mode, no price (the testnet sends no fee)", map[string]string{}, false},
		{"free tier off the budget, a price, no reserve", map[string]string{"DENDRA_FREE_TIER": "1", "DENDRA_MIN_GAS_PRICES": "0.0025udndr"}, true},
		{"armed budget, a price, no reserve", map[string]string{"DENDRA_FREE_TIER": "1", "DENDRA_MIN_GAS_PRICES": "0.0025udndr",
			"DENDRA_FREE_UDNDR_DAY": "20000000", "DENDRA_FREE_MAX_FEE_UDNDR": "20000", "DENDRA_QUOTA_FILE": "/q.json"}, true},
		{"armed budget, a price, a zero reserve", map[string]string{"DENDRA_FREE_TIER": "1", "DENDRA_MIN_GAS_PRICES": "0.0025udndr",
			"DENDRA_FREE_UDNDR_DAY": "20000000", "DENDRA_FREE_MAX_FEE_UDNDR": "20000", "DENDRA_QUOTA_FILE": "/q.json",
			"DENDRA_GAS_RESERVE_UDNDR": "0"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range base {
				env[k] = v
			}
			for k, v := range c.over {
				env[k] = v
			}
			code, msg := refusalOf(t, env)
			if c.refused && (code != 2 || !strings.Contains(msg, "DENDRA_GAS_RESERVE_UDNDR")) {
				t.Errorf("code %d, message %q: want a refusal (2) that names DENDRA_GAS_RESERVE_UDNDR", code, msg)
			}
			if !c.refused && code != 0 {
				t.Errorf("code %d, message %q: want a start", code, msg)
			}
		})
	}
}

// s12, at the source: a transaction with a fee and no reserve is never broadcast, not even by a
// configuration that the start-up guard did not see (tx.go::chainClient.txFrom). Before the fix it
// went out under --gas auto, its fee whatever the estimate times 1.6 gave.
func TestOpeningNoFeeWithoutReserve(t *testing.T) {
	for _, reserve := range []int64{0, -1} {
		chain := verdictFixture(t, "ok")
		chain.cfg.gasReserve = reserve
		meter := &txMeter{}
		out, _ := chain.settleMetered("job1", 7, "payer", 7000, meter)
		logged, _ := os.ReadFile(os.Getenv("GW_LOG"))
		var broadcasts []string
		for _, line := range strings.Split(string(logged), "\n") {
			if strings.HasPrefix(line, "tx jobs ") {
				broadcasts = append(broadcasts, line)
			}
		}
		recs := meter.records()
		if len(broadcasts) != 0 || len(recs) != 1 || recs[0].class != txNotSent || out == nil ||
			!strings.Contains(out.Reason, "nothing was sent") || !strings.Contains(out.Reason, "DENDRA_GAS_RESERVE_UDNDR") {
			t.Errorf("reserve %d: transactions %q, records %+v, outcome %+v; want nothing run, with a reason naming the reserve",
				reserve, broadcasts, recs, out)
		}
	}
}

// s2: an armed budget behind DENDRA_TRUST_PROXY=1 reads the client's address from X-Forwarded-For,
// so without DENDRA_TRUSTED_PROXY any peer that reaches the port picks its own quota bucket. It
// refuses to start (freebudget.go::checkFreeBudget); with the proxy named, it starts.
func TestOpeningTrustProxyNeedsTheProxy(t *testing.T) {
	budget := func(over map[string]string) map[string]string {
		env := map[string]string{
			"DENDRA_GW_HOST": "127.0.0.1", "DENDRA_FREE_TIER": "1", "DENDRA_CHAIN_READ": "cli",
			"DENDRA_FREE_UDNDR_DAY": "20000000", "DENDRA_FREE_MAX_FEE_UDNDR": "20000",
			"DENDRA_QUOTA_FILE":    filepath.Join(t.TempDir(), "quota.json"),
			"DENDRA_FREE_POW_BITS": "20", "DENDRA_MIN_GAS_PRICES": "0.01udndr", "DENDRA_GAS_RESERVE_UDNDR": "6306",
		}
		for k, v := range over {
			env[k] = v
		}
		return env
	}
	if code, msg := refusalOf(t, budget(nil)); code != 0 {
		t.Fatalf("the budget without a proxy must start: %d %s", code, msg)
	}
	for _, over := range []map[string]string{
		{"DENDRA_TRUST_PROXY": "1"},
		{"DENDRA_TRUST_PROXY": "1", "DENDRA_PUBLIC": "1", "DENDRA_API_KEY": strings.Repeat("k", 32)},
		{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": ""},
		// A range trusts every peer in it (security review S-1): 0.0.0.0/0 reopens the hole whole,
		// the docker network's /16 lets every container pick its bucket. One address, the proxy's.
		{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "0.0.0.0/0"},
		{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "172.18.0.0/16"},
		{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "172.18.0.0/31"},
		{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "::/0"},
		{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": "fd00::/127"},
	} {
		code, msg := refusalOf(t, budget(over))
		if code != 2 || !strings.Contains(msg, "DENDRA_TRUSTED_PROXY") {
			t.Errorf("%v: code %d, message %q; want a refusal (2) naming DENDRA_TRUSTED_PROXY", over, code, msg)
		}
	}
	for _, proxy := range []string{"192.0.2.18", "192.0.2.18/32", "fd00::1", "fd00::1/128"} {
		if code, msg := refusalOf(t, budget(map[string]string{"DENDRA_TRUST_PROXY": "1", "DENDRA_TRUSTED_PROXY": proxy})); code != 0 {
			t.Errorf("DENDRA_TRUSTED_PROXY=%s: code %d, message %q; want a start", proxy, code, msg)
		}
	}
	// Paid mode spends the caller's own account: its per-address count is not money, and is left as it was.
	paid := map[string]string{"DENDRA_GW_HOST": "127.0.0.1", "DENDRA_FREE_TIER": "0", "DENDRA_TRUST_PROXY": "1",
		"DENDRA_MIN_GAS_PRICES": "0.01udndr", "DENDRA_GAS_RESERVE_UDNDR": "6306"}
	if code, msg := refusalOf(t, paid); code != 0 {
		t.Errorf("paid mode behind a proxy: code %d, message %q; want a start", code, msg)
	}
}
