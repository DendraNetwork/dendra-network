package main

import (
	"context"
	"errors"
	"math/big"
	"net"
	"strings"
	"testing"
)

// scripted is a runner that answers each dendrad call by its first words and records every argv.
type scripted struct {
	calls   [][]string
	answers map[string]struct {
		out string
		err error
	}
}

func (s *scripted) run(_ context.Context, argv []string) (string, error) {
	s.calls = append(s.calls, argv)
	key := strings.Join(argv[1:min(4, len(argv))], " ")
	for k, a := range s.answers {
		if strings.HasPrefix(key, k) {
			return a.out, a.err
		}
	}
	return "", errors.New("exit status 1")
}

func (s *scripted) set(prefix, out string, err error) {
	if s.answers == nil {
		s.answers = map[string]struct {
			out string
			err error
		}{}
	}
	s.answers[prefix] = struct {
		out string
		err error
	}{out, err}
}

func testCLI(r *scripted) *cliChain {
	return &cliChain{dendrad: "dendrad", keyName: "accounts", keyringDir: "/run/keyring", node: "tcp://node:26757",
		chainID: "dendra-mainnet-1", gas: sendGas, feeUdndr: 250, run: r.run}
}

func flagValue(argv []string, name string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == name {
			return argv[i+1]
		}
	}
	return ""
}

// The one transaction: from the key, to the address, the constant amount, the fixed gas and fee, a timeout height,
// sync broadcast. The bench reads the argv that is run, not a copy of it.
func TestSendArgvIsTheOneTransfer(t *testing.T) {
	r := &scripted{}
	r.set("tx bank send", `{"height":"0","txhash":"ABCD","code":0,"raw_log":""}`, nil)
	c := testCLI(r)
	res := c.send(context.Background(), testAddr(1), 4321)
	if res.class != sendAccepted || res.txhash != "ABCD" {
		t.Fatalf("result %+v", res)
	}
	argv := r.calls[0]
	if strings.Join(argv[:7], " ") != "dendrad tx bank send accounts "+testAddr(1)+" 1udndr" {
		t.Fatalf("argv %v", argv)
	}
	for flag, want := range map[string]string{"--gas": "100000", "--fees": "250udndr", "--timeout-height": "4321",
		"--broadcast-mode": "sync", "--chain-id": "dendra-mainnet-1", "--keyring-backend": "test",
		"--keyring-dir": "/run/keyring", "--node": "tcp://node:26757", "--output": "json"} {
		if got := flagValue(argv, flag); got != want {
			t.Errorf("%s = %q, want %q", flag, got, want)
		}
	}
	for _, a := range argv {
		if a == "--gas-adjustment" || a == "auto" || a == "--dry-run" || a == "--gas-prices" {
			t.Errorf("argv carries %s: the fee is fixed at the start", a)
		}
	}
	if !strings.Contains(strings.Join(argv, " "), " --yes ") {
		t.Errorf("argv does not confirm by itself: %v", argv)
	}
}

func TestClassifySend(t *testing.T) {
	for _, c := range []struct {
		out  string
		err  error
		want sendClass
	}{
		{`{"txhash":"AB","code":0}`, nil, sendAccepted},
		{"gas estimate: 70000\n" + `{"txhash":"AB","code":0}`, nil, sendAccepted},
		{`{"txhash":"AB"}`, nil, sendAccepted},
		{`{"txhash":"AB","code":13,"raw_log":"insufficient fees"}`, nil, sendRefused},
		{`{"txhash":"AB","code":"32"}`, nil, sendRefused},
		{`{"txhash":"AB","code":"x"}`, nil, sendUnknown},
		{"", errors.New("signal: killed"), sendUnknown},
		{"Error: post failed: context deadline exceeded", errors.New("exit status 1"), sendUnknown},
		{`{"code":0}`, nil, sendUnknown},
		{"not json", nil, sendUnknown},
	} {
		if got := classifySend(c.out, c.err); got.class != c.want {
			t.Errorf("%q: class %d, want %d", c.out, got.class, c.want)
		}
	}
}

func TestAccountExistsReadsNotFoundOnlyForThatAccount(t *testing.T) {
	a := testAddr(2)
	r := &scripted{}
	c := testCLI(r)
	r.set("query auth account", "Error: rpc error: code = NotFound desc = account "+a+" not found: key not found", errors.New("exit status 1"))
	if ok, err := c.accountExists(context.Background(), a); ok || err != nil {
		t.Fatalf("not found: %v %v, want false nil", ok, err)
	}
	r.set("query auth account", "Error: rpc error: code = Unavailable desc = connection refused", errors.New("exit status 1"))
	if _, err := c.accountExists(context.Background(), a); err == nil {
		t.Fatalf("a node that does not answer reads as no account")
	}
	r.set("query auth account", "Error: rpc error: code = NotFound desc = account "+testAddr(3)+" not found", errors.New("exit status 1"))
	if _, err := c.accountExists(context.Background(), a); err == nil {
		t.Fatalf("NotFound about another account reads as no account for this one")
	}
	r.set("query auth account", `{"account":{"type":"/cosmos.auth.v1beta1.BaseAccount","value":{"address":"`+a+`"}}}`, nil)
	if ok, err := c.accountExists(context.Background(), a); !ok || err != nil {
		t.Fatalf("an account: %v %v", ok, err)
	}
	r.set("query auth account", `{}`, nil)
	if _, err := c.accountExists(context.Background(), a); err == nil {
		t.Fatalf("an empty answer reads as an account")
	}
}

func TestParseBalance(t *testing.T) {
	for _, c := range []struct {
		out  string
		want int64
		ok   bool
	}{
		{`{"balance":{"denom":"udndr","amount":"2000000"}}`, 2000000, true},
		// dendrad prints a query indented over many lines (seen on the disposable chain, accounts_disposable_test.sh).
		{"{\n  \"balance\": {\n    \"denom\": \"udndr\",\n    \"amount\": \"777\"\n  }\n}\n", 777, true},
		{"a notice\n{\n  \"balance\": {\n    \"denom\": \"udndr\",\n    \"amount\": \"5\"\n  }\n}", 5, true},
		{"{\n  \"balance\": {\n    \"denom\": \"udndr\",\n", 0, false},
		{`{"balance":{"denom":"udndr","amount":"0"}}`, 0, true},
		{`{"balance":{"denom":"uatom","amount":"5"}}`, 0, false},
		{`{"balance":{"denom":"udndr","amount":"99999999999999999999999"}}`, 0, false},
		{`{"balance":{"denom":"udndr","amount":"-1"}}`, 0, false},
		{`{"balance":{"denom":"udndr","amount":"1.5"}}`, 0, false},
		{`{}`, 0, false},
		{`nope`, 0, false},
	} {
		got, err := parseBalance(c.out)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("%s: %d %v, want %d ok=%v", c.out, got, err, c.want, c.ok)
		}
	}
}

func TestParseStatus(t *testing.T) {
	st, err := parseStatus(`{"node_info":{"network":"dendra-mainnet-1"},"sync_info":{"latest_block_height":"812","catching_up":false}}`)
	if err != nil || st.height != 812 || st.chainID != "dendra-mainnet-1" || st.catchingUp {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = parseStatus(`{"NodeInfo":{"network":"x"},"SyncInfo":{"latest_block_height":"5","catching_up":true}}`)
	if err != nil || st.height != 5 || !st.catchingUp {
		t.Fatalf("CamelCase: %+v %v", st, err)
	}
	for _, bad := range []string{
		`{"node_info":{"network":"x"},"sync_info":{"latest_block_height":"","catching_up":false}}`,
		`{"node_info":{"network":"x"},"sync_info":{"latest_block_height":"0","catching_up":false}}`,
		`{"node_info":{"network":"x"},"sync_info":{"latest_block_height":"9"}}`,
		`{"node_info":{},"sync_info":{"latest_block_height":"9","catching_up":false}}`,
		`{}`, `x`,
	} {
		if _, err := parseStatus(bad); err == nil {
			t.Errorf("%s: read as a status", bad)
		}
	}
}

func TestKeyAddressRefusesAMissingKey(t *testing.T) {
	r := &scripted{}
	c := testCLI(r)
	r.set("keys show accounts", "Error: accounts.info: key not found", errors.New("exit status 1"))
	if _, err := c.keyAddress(context.Background()); err == nil || !strings.Contains(err.Error(), "not in /run/keyring") {
		t.Fatalf("missing key: %v", err)
	}
	r.set("keys show accounts", "something else\n", nil)
	if _, err := c.keyAddress(context.Background()); err == nil {
		t.Fatalf("a non-address read as the key's address")
	}
	r.set("keys show accounts", testAddr(5)+"\n", nil)
	if a, err := c.keyAddress(context.Background()); err != nil || a != testAddr(5) {
		t.Fatalf("%q %v", a, err)
	}
}

func TestConfig(t *testing.T) {
	base := map[string]string{
		"DENDRA_ACCOUNTS_KEY": "accounts", "DENDRA_ACCOUNTS_KEYRING_DIR": "/run/keyring", "DENDRA_NODE": "tcp://n:1",
		"DENDRA_CHAIN_ID": "dendra-mainnet-1", "DENDRA_ACCOUNTS_DATA_DIR": "/data", "DENDRA_ACCOUNTS_GAS_PRICE": "0.0025udndr",
		"DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR": "100000", "DENDRA_ACCOUNTS_TRUSTED_PROXY": "192.0.2.254",
	}
	envOf := func(over map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := over[k]; ok {
				return v
			}
			return base[k]
		}
	}
	c, err := loadConfig(envOf(nil))
	if err != nil || c.feeUdndr != 250 || c.minBalance != 100000 {
		t.Fatalf("%+v %v", c, err)
	}
	// The contract with the front: 127.0.0.1:8661 and 1 KiB bodies by default; the proxy is the one named.
	if c.listen != "127.0.0.1:8661" || !c.trustedProxy.Equal(net.ParseIP("192.0.2.254")) || c.maxBody != 1024 {
		t.Fatalf("the contract values are not the contract: listen %q, proxy %v, body %d", c.listen, c.trustedProxy, c.maxBody)
	}
	// The floor defaults to the owner's decision (R276): 0.1 DNDR.
	if c, err := loadConfig(envOf(map[string]string{"DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR": ""})); err != nil || c.minBalance != 100000 {
		t.Fatalf("the default floor: %d %v", c.minBalance, err)
	}
	if c, err := loadConfig(envOf(map[string]string{"DENDRA_ACCOUNTS_MAX_BODY_BYTES": "512"})); err != nil || c.maxBody != 512 {
		t.Fatalf("a lower body limit: %d %v", c.maxBody, err)
	}
	for name, over := range map[string]map[string]string{
		"no key name":         {"DENDRA_ACCOUNTS_KEY": ""},
		"no keyring":          {"DENDRA_ACCOUNTS_KEYRING_DIR": ""},
		"no node":             {"DENDRA_NODE": ""},
		"no chain":            {"DENDRA_CHAIN_ID": ""},
		"no data":             {"DENDRA_ACCOUNTS_DATA_DIR": ""},
		"no price":            {"DENDRA_ACCOUNTS_GAS_PRICE": ""},
		"zero price":          {"DENDRA_ACCOUNTS_GAS_PRICE": "0udndr"},
		"other denom":         {"DENDRA_ACCOUNTS_GAS_PRICE": "0.0025uatom"},
		"fraction price":      {"DENDRA_ACCOUNTS_GAS_PRICE": "1/400udndr"},
		"price too high":      {"DENDRA_ACCOUNTS_GAS_PRICE": "1udndr"},
		"no trusted proxy":    {"DENDRA_ACCOUNTS_TRUSTED_PROXY": ""},
		"proxy of spaces":     {"DENDRA_ACCOUNTS_TRUSTED_PROXY": "  "},
		"floor of zero":       {"DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR": "0"},
		"floor not a number":  {"DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR": "1e6"},
		"floor below one day": {"DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR": "12549"},
		"mnemonic in env":     {"DENDRA_ACCOUNTS_MNEMONIC": "abandon abandon"},
		"private key in env":  {"DENDRA_ACCOUNTS_PRIVKEY": "00ff"},
		"proxy not an ip":     {"DENDRA_ACCOUNTS_TRUSTED_PROXY": "10.0.0.0/8"},
		"body above 1 KiB":    {"DENDRA_ACCOUNTS_MAX_BODY_BYTES": "1025"},
		"body of zero":        {"DENDRA_ACCOUNTS_MAX_BODY_BYTES": "0"},
	} {
		if _, err := loadConfig(envOf(over)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := loadConfig(envOf(map[string]string{"DENDRA_ACCOUNTS_MIN_BALANCE_UDNDR": "12550"})); err != nil {
		t.Errorf("a floor of exactly one day: %v", err)
	}
}

func TestFeeIsRoundedUp(t *testing.T) {
	for _, c := range []struct {
		price string
		want  int64
	}{{"0.0025", 250}, {"0.00251", 251}, {"0.000001", 1}, {"0.05", 5000}} {
		r, _ := new(big.Rat).SetString(c.price)
		if got, err := feeFor(sendGas, r); err != nil || got != c.want {
			t.Errorf("%s: %d %v, want %d", c.price, got, err, c.want)
		}
	}
	r, _ := new(big.Rat).SetString("0.05001")
	if _, err := feeFor(sendGas, r); err == nil {
		t.Errorf("a fee above maxFeeUdndr is accepted")
	}
}

func TestTheAmountIsAboveZeroAndAtMostTheCap(t *testing.T) {
	for in, want := range map[int64]bool{-1: false, 0: false, 1: true, maxOpenAmountUdndr + 1: false, 1000000: false} {
		if got := validAmount(in); got != want {
			t.Errorf("validAmount(%d) = %v, want %v", in, got, want)
		}
	}
	if !validAmount(openAmountUdndr) {
		t.Fatalf("the opening amount %d breaks 0 < amount <= %d", openAmountUdndr, maxOpenAmountUdndr)
	}
}

func TestAmountsAreWrittenInDNDRFirst(t *testing.T) {
	for in, want := range map[int64]string{
		0: "0 DNDR (0 udndr)", 1: "0.000001 DNDR (1 udndr)", 251: "0.000251 DNDR (251 udndr)",
		100000: "0.1 DNDR (100000 udndr)", 2000000: "2 DNDR (2000000 udndr)", 12550: "0.01255 DNDR (12550 udndr)",
		30000000: "30 DNDR (30000000 udndr)",
	} {
		if got := dndr(in); got != want {
			t.Errorf("dndr(%d) = %q, want %q", in, got, want)
		}
	}
}
