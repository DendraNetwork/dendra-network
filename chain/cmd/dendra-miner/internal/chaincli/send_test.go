package chaincli

import (
	"errors"
	"strings"
	"testing"
)

const (
	sendFrom = "dendra1qyqszqgpqyqszqgpqyqszqgpqyqszqgpjnp7du"
	sendTo   = "dendra1pg9q5zs2pg9q5zs2pg9q5zs2pg9q5zs2kcfxne"
)

// The sweep's transfer is one `tx bank send` from this identity's key to the wallet, of the amount asked in udndr,
// at the declared price, on the chain and node of the settings, the recipient after the "--" terminator.
func TestSendBalanceArgv(t *testing.T) {
	t.Setenv(GasPriceEnv, "0.0025udndr")
	dir := argvFake(t, okTx)
	c := &Chain{ID: "m1", ChainID: mainnetChain, Backend: "file", KeyDir: "/keys", Node: "tcp://127.0.0.1:26657"}
	out, err := c.SendBalance(sendFrom, sendTo, 1234567)
	if err != nil {
		t.Fatal(err, out)
	}
	calls := recorded(t, dir)
	if len(calls) != 1 {
		t.Fatalf("calls %q", calls)
	}
	call := calls[0]
	for _, want := range []string{"tx bank send --gas-prices 0.0025udndr ", " --keyring-backend file --keyring-dir /keys ", " --chain-id dendra ", " --node tcp://127.0.0.1:26657 ", " -- m1 " + sendTo + " 1234567udndr"} {
		if !strings.Contains(call, want) {
			t.Fatalf("transfer %q lacks %q", call, want)
		}
	}
	if !strings.HasSuffix(call, " -- m1 "+sendTo+" 1234567udndr") {
		t.Fatalf("something follows the amount: %q", call)
	}
}

// A recipient that is not another dendra1 address, an amount of zero, a chain or key not named, the relay, and a
// chain whose price is not declared are each refused before the CLI runs: nothing is signed.
func TestSendBalanceRefusals(t *testing.T) {
	ok := func() *Chain { return &Chain{ID: "m1", ChainID: mainnetChain, Backend: "test"} }
	for _, c := range []struct {
		name, to, price string
		amount          uint64
		chain           func() *Chain
	}{
		{"self", sendFrom, "1udndr", 5, ok},
		{"empty", "", "1udndr", 5, ok},
		{"other prefix", "cosmos1pg9q5zs2pg9q5zs2pg9q5zs2pg9q5zs2kcfxne", "1udndr", 5, ok},
		{"upper case", strings.ToUpper(sendTo), "1udndr", 5, ok},
		{"short", "dendra1pg9q5zs2pg9q5zs2", "1udndr", 5, ok},
		{"flag", "--from=dendra1pg9q5zs2pg9q5zs2pg9q5zs2pg9q5zs2kcfxne", "1udndr", 5, ok},
		{"two", sendTo + " " + sendTo, "1udndr", 5, ok},
		{"zero", sendTo, "1udndr", 0, ok},
		{"no chain id", sendTo, "1udndr", 5, func() *Chain { c := ok(); c.ChainID = ""; return c }},
		{"relay", sendTo, "1udndr", 5, func() *Chain { c := ok(); c.ChainID = "https://relay/relay-write/x"; return c }},
		{"no key", sendTo, "1udndr", 5, func() *Chain { c := ok(); c.ID = ""; return c }},
		{"no price", sendTo, "", 5, ok},
		{"zero price", sendTo, "0udndr", 5, ok},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(GasPriceEnv, c.price)
			dir := argvFake(t, okTx)
			_, err := c.chain().SendBalance(sendFrom, c.to, c.amount)
			if !errors.Is(err, ErrMessageRefused) {
				t.Fatalf("not refused: %v", err)
			}
			if calls := recorded(t, dir); calls != nil {
				t.Fatalf("the CLI ran for a refused transfer: %q", calls)
			}
		})
	}
}

// The CLI's failure is returned with what it printed, never taken for a sent transfer.
func TestSendBalanceCLIFailure(t *testing.T) {
	t.Setenv(GasPriceEnv, "1udndr")
	argvFake(t, `echo "insufficient funds" >&2; exit 1`)
	c := &Chain{ID: "m1", ChainID: mainnetChain, Backend: "test"}
	out, err := c.SendBalance(sendFrom, sendTo, 5)
	if err == nil || !strings.Contains(out, "insufficient funds") {
		t.Fatalf("failure lost: %v %q", err, out)
	}
}
