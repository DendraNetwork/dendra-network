package chaincli

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"
)

// The kit's gas price follows the node's grammar (docker/entrypoint-chain.sh::dendra_min_gas_prices): a
// positive decimal followed by udndr, zero allowed on the running testnet only, and nothing defaulted
// outside it.
func TestGasPriceGrammar(t *testing.T) {
	for _, c := range []struct {
		chain, raw, want string
		ok               bool
	}{
		{"dendra-testnet", "", "", true},
		{"dendra-testnet", "0udndr", "", true},
		{"dendra-testnet", "0.000udndr", "", true},
		{"dendra-testnet", "0.0025udndr", "0.0025udndr", true},
		{"dendra-testnet", "0", "", false},
		{"dendra", "", "", false},
		{"dendra", "0udndr", "", false},
		{"dendra", "0.000udndr", "", false},
		{"dendra", "00udndr", "", false},
		{"dendra", "0.0025udndr", "0.0025udndr", true},
		{"dendra", "1udndr", "1udndr", true},
		{"dendra", "0.000000000000000001udndr", "0.000000000000000001udndr", true},
		{"dendra", "0.0000000000000000001udndr", "", false},
		{"dendra", "0.0025", "", false},
		{"dendra", "0.0025stake", "", false},
		{"dendra", "0.0025UDNDR", "", false},
		{"dendra", "-1udndr", "", false},
		{"dendra", "+1udndr", "", false},
		{"dendra", "1e-3udndr", "", false},
		{"dendra", "0x1udndr", "", false},
		{"dendra", ".5udndr", "", false},
		{"dendra", "5.udndr", "", false},
		{"dendra", "1.2.3udndr", "", false},
		{"dendra", " 0.0025udndr", "", false},
		{"dendra", "0.0025udndr ", "", false},
		{"dendra", "0.0025udndr,1stake", "", false},
		{"dendra", "udndr", "", false},
		{"miner-bench", "", "", false},
	} {
		got, err := GasPrice(c.chain, c.raw)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("GasPrice(%q, %q) = %q, %v; want %q ok=%v", c.chain, c.raw, got, err, c.want, c.ok)
		}
		if err != nil && !errors.Is(err, ErrGasPrice) {
			t.Errorf("GasPrice(%q, %q): error %v does not wrap ErrGasPrice", c.chain, c.raw, err)
		}
	}
}

// argvFake records every call's argv, one call per line, and answers with the broadcast document of
// answer, a shell fragment that sees the call's arguments in "$*".
func argvFake(t *testing.T, answer string) string {
	t.Helper()
	return fake(t, `echo "$*" >> "$0.calls"; `+answer)
}

func recorded(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "dendrad.calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

const (
	okTx         = `printf '{"txhash":"ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB","code":0,"codespace":"","raw_log":""}'`
	feeTooLowTx  = `printf '{"txhash":"ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB","code":13,"codespace":"sdk","raw_log":"insufficient fees; got:  required: 500udndr: insufficient fee"}'`
	payOrRefuse  = `case "$*" in *--gas-prices*) ` + okTx + ` ;; *) ` + feeTooLowTx + ` ;; esac`
	mainnetChain = "dendra"
)

// A message outside the protocol's work pays at the declared price, through the CLI's own rounding
// (`--gas-prices` with the simulated gas: the fee is gas times price, rounded up, as the ante requires).
func TestPaidMessageCarriesTheGasPrice(t *testing.T) {
	t.Setenv(GasPriceEnv, "0.0025udndr")
	dir := argvFake(t, okTx)
	c := &Chain{ID: "m", ChainID: mainnetChain, Backend: "test"}
	for _, sub := range []string{"update-miner", "rotate-miner-keys", "delete-miner", "adjudicate-dispute", "claim-subsidy"} {
		if _, err := c.Tx(sub, nil, nil); err != nil {
			t.Fatal(sub, err)
		}
	}
	calls := recorded(t, dir)
	if len(calls) != 5 {
		t.Fatalf("calls %q", calls)
	}
	for _, call := range calls {
		if !strings.Contains(call, " --gas-prices 0.0025udndr ") || strings.Contains(call, "--fees") {
			t.Fatalf("a paid message went out without the price: %q", call)
		}
	}
}

// Outside the running testnet a paid message without a declared price is refused before the CLI runs:
// no price is guessed, and nothing is signed.
func TestPaidMessageRefusedWithoutAPrice(t *testing.T) {
	t.Setenv(GasPriceEnv, "")
	dir := argvFake(t, okTx)
	c := &Chain{ID: "m", ChainID: mainnetChain, Backend: "test"}
	_, err := c.Tx("adjudicate-dispute", nil, []string{"--job-id", "1"})
	if !errors.Is(err, ErrGasPrice) || !strings.Contains(err.Error(), GasPriceEnv) {
		t.Fatalf("paid message without a price: %v", err)
	}
	t.Setenv(GasPriceEnv, "0udndr")
	if _, err := c.Tx("update-miner", nil, nil); !errors.Is(err, ErrGasPrice) {
		t.Fatalf("paid message at a zero price outside the testnet: %v", err)
	}
	if calls := recorded(t, dir); calls != nil {
		t.Fatalf("the CLI ran for a refused transaction: %q", calls)
	}
}

// On the running testnet nothing changes: no price declared is the zero price, and no fee flag is sent.
func TestTestnetSendsNoFee(t *testing.T) {
	t.Setenv(GasPriceEnv, "")
	dir := argvFake(t, okTx)
	c := &Chain{ID: "m", ChainID: "dendra-testnet", Backend: "test"}
	for _, sub := range []string{"update-miner", "create-commit", "adjudicate-dispute"} {
		if _, err := c.Tx(sub, nil, nil); err != nil {
			t.Fatal(sub, err)
		}
	}
	for _, call := range recorded(t, dir) {
		if strings.Contains(call, "--gas-prices") || strings.Contains(call, "--fees") {
			t.Fatalf("a fee went out on the testnet: %q", call)
		}
	}
}

// A work message goes out without a fee first: the chain exempts it within its quota
// (x/jobs/keeper/free_work.go::FreeWork). Past the quota the node answers code 13 of the sdk codespace at
// the broadcast, and the kit sends it again once, paying.
func TestWorkMessageGoesFreeThenPaysPastTheQuota(t *testing.T) {
	t.Setenv(GasPriceEnv, "0.0025udndr")
	dir := argvFake(t, payOrRefuse)
	c := &Chain{ID: "m", ChainID: mainnetChain, Backend: "test"}
	out, err := c.Tx("prove-availability", []string{"dm1m", "ab", "cd"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, code, ok := Transaction(out); !ok || code != 0 {
		t.Fatalf("answer %q", out)
	}
	calls := recorded(t, dir)
	if len(calls) != 2 || strings.Contains(calls[0], "--gas-prices") || !strings.Contains(calls[1], " --gas-prices 0.0025udndr ") {
		t.Fatalf("calls %q", calls)
	}
}

// Within the quota a work message costs nothing: one call, no fee flag.
func TestWorkMessageWithinTheQuotaPaysNothing(t *testing.T) {
	t.Setenv(GasPriceEnv, "0.0025udndr")
	dir := argvFake(t, okTx)
	c := &Chain{ID: "m", ChainID: mainnetChain, Backend: "test"}
	for _, sub := range []string{"create-miner", "create-commit", "prove-availability", "set-served-models", "declare-judge"} {
		if _, err := c.Tx(sub, nil, nil); err != nil {
			t.Fatal(sub, err)
		}
	}
	calls := recorded(t, dir)
	if len(calls) != 5 {
		t.Fatalf("calls %q", calls)
	}
	for _, call := range calls {
		if strings.Contains(call, "--gas-prices") || strings.Contains(call, "--fees") {
			t.Fatalf("a work message paid within its quota: %q", call)
		}
	}
}

// The paid retry happens once: a node that still answers code 13 to the paid transaction gets no third
// attempt, and its answer is returned as it came.
func TestPaidRetryHappensOnce(t *testing.T) {
	t.Setenv(GasPriceEnv, "0.0025udndr")
	dir := argvFake(t, feeTooLowTx)
	c := &Chain{ID: "m", ChainID: mainnetChain, Backend: "test"}
	out, _ := c.Tx("create-commit", []string{"k"}, nil)
	if _, code, _ := Transaction(out); code != 13 {
		t.Fatalf("answer %q", out)
	}
	if calls := recorded(t, dir); len(calls) != 2 {
		t.Fatalf("calls %q", calls)
	}
}

// Past the quota without a declared price the kit does not pay: the node's refusal comes back with an
// error that names the missing price.
func TestWorkMessagePastTheQuotaWithoutAPrice(t *testing.T) {
	t.Setenv(GasPriceEnv, "")
	dir := argvFake(t, payOrRefuse)
	c := &Chain{ID: "m", ChainID: mainnetChain, Backend: "test"}
	out, err := c.Tx("create-commit", []string{"k"}, nil)
	if !errors.Is(err, ErrGasPrice) {
		t.Fatalf("err %v", err)
	}
	if _, code, _ := Transaction(out); code != 13 {
		t.Fatalf("answer %q", out)
	}
	if calls := recorded(t, dir); len(calls) != 1 {
		t.Fatalf("calls %q", calls)
	}
}

// Only code 13 of the sdk codespace is the fee refusal: a module's own code 13, a sequence mismatch or an
// unreadable answer never turns into a paid attempt.
func TestOnlyTheSDKFeeRefusalPays(t *testing.T) {
	for _, answer := range []string{
		`printf '{"txhash":"ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB","code":13,"codespace":"jobs","raw_log":"x"}'`,
		`printf '{"txhash":"ABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABABAB","code":32,"codespace":"sdk","raw_log":"account sequence mismatch"}'`,
		`printf 'not json insufficient fee'`,
		`printf '{"code":13,"codespace":"sdk","raw_log":"no hash"}'`,
	} {
		t.Setenv(GasPriceEnv, "0.0025udndr")
		dir := argvFake(t, answer)
		c := &Chain{ID: "m", ChainID: mainnetChain, Backend: "test"}
		_, _ = c.TxRetry("create-commit", []string{"k"}, nil, func(string) bool { return false })
		for _, call := range recorded(t, dir) {
			if strings.Contains(call, "--gas-prices") {
				t.Fatalf("answer %s made the kit pay: %q", answer, call)
			}
		}
	}
}

func TestTxRetryReportsTheFinalAttempt(t *testing.T) {
	for _, tc := range []struct {
		name, last, wantError string
	}{
		{"failed retry", "printf 'connection refused' >&2; exit 2", "exit status 2: connection refused"},
		{"successful retry", okTx, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(GasPriceEnv, "")
			dir := argvFake(t, `if [ ! -e "$0.retried" ]; then
				touch "$0.retried"
				printf 'account sequence mismatch' >&2
				exit 1
			fi
			`+tc.last)
			c := &Chain{ID: "m", ChainID: testnetChainID, Backend: "test"}
			out, err := c.TxRetry("create-commit", nil, nil, func(out string) bool {
				return strings.Contains(out, "account sequence mismatch")
			})
			if calls := recorded(t, dir); len(calls) != 2 {
				t.Fatalf("got %d attempts, want 2", len(calls))
			}
			if tc.wantError != "" {
				if err == nil || err.Error() != tc.wantError || out != "connection refused" {
					t.Fatalf("output %q, error %v, want the final attempt's failure", out, err)
				}
				return
			}
			if _, code, ok := Transaction(out); err != nil || !ok || code != 0 {
				t.Fatalf("output %q, error %v, want a successful broadcast", out, err)
			}
		})
	}
}

// The kit's free list is the chain's: every message the kit signs is sent free first exactly when
// x/jobs/keeper/free_work.go::freeWorkMiner names its type. The chain's switch is read from the source, so
// a type added to or removed from the exemption fails here until the kit follows.
func TestWorkMessagesAreTheChainsExemption(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "x", "jobs", "keeper", "free_work.go"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	i := strings.Index(body, "func (k Keeper) freeWorkMiner(")
	if i < 0 {
		t.Fatal("freeWorkMiner not found")
	}
	exempt := map[string]bool{}
	for _, m := range regexp.MustCompile(`case \*types\.Msg([A-Za-z]+):`).FindAllStringSubmatch(body[i:], -1) {
		exempt[kebab(m[1])] = true
	}
	if len(exempt) < 5 {
		t.Fatalf("read %d exempt types from the chain, expected the switch: %v", len(exempt), exempt)
	}
	for sub := range Messages {
		if WorkMessages[sub] != exempt[sub] {
			t.Errorf("%s: kit sends it free first = %v, chain exempts it = %v", sub, WorkMessages[sub], exempt[sub])
		}
	}
	for sub := range WorkMessages {
		if !Messages[sub] {
			t.Errorf("%s is a work message the kit does not sign", sub)
		}
	}
}

func kebab(name string) string {
	var b strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('-')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}
