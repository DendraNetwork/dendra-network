package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
)

// The payout the kit writes: the wallet setting first; without one, an owner the chain records as a payout address;
// else none, said when an owner is refused, so that the chain pays the operator.
func TestPayoutOfTakesTheWalletThenTheOwner(t *testing.T) {
	enc := func(b byte) string {
		a, err := bech32.ConvertAndEncode("dendra", bytes.Repeat([]byte{b}, 20))
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	wallet, owner := enc(7), enc(8)
	broken := owner[:len(owner)-1] + "q"
	if broken == owner {
		broken = owner[:len(owner)-1] + "p"
	}
	cases := []struct {
		wallet, owner, want, said string
	}{
		{wallet, owner, wallet, ""},
		{wallet, "", wallet, ""},
		{"", owner, owner, ""},
		{"", strings.ToUpper(owner), "", "is not written as the payout address"},
		{"", broken, "", "is not written as the payout address"},
		{"", "", "", ""},
	}
	for _, c := range cases {
		var log bytes.Buffer
		if got := payoutOf(c.wallet, c.owner, &log); got != c.want {
			t.Errorf("payoutOf(%q, %q) = %q, want %q", c.wallet, c.owner, got, c.want)
		}
		if (c.said == "") != (log.Len() == 0) || !strings.Contains(log.String(), c.said) {
			t.Errorf("payoutOf(%q, %q) said %q", c.wallet, c.owner, log.String())
		}
	}
}

// keys provision refuses a --wallet that is no payout address before any key is opened, and never prints a value that
// is not written like an address: a recovery phrase or a key pasted there stays off the terminal and its logs. An
// address one character off is printed, so that the operator sees which one was refused.
func TestKeysProvisionRefusesAWalletWithoutPrintingASecret(t *testing.T) {
	key := strings.Repeat("a1b2c3d4", 8)
	for _, c := range []struct{ name, value, hidden string }{
		{"phrase", "zebra canyon velvet orbit", "canyon"},
		{"hex-key", key, key[:16]},
		{"0x-key", "0x" + key, key[:16]},
		{"dashes", "zebra-canyon-velvet-orbit", "canyon"},
	} {
		var rc int
		out := stderrOf(t, func() { rc = keysProvision(map[string]string{"id": "dm1x", "keydir": t.TempDir(), "wallet": c.value}) })
		if rc != exitRefused || !strings.Contains(out, "provision refused: --wallet") {
			t.Fatalf("%s: exit %d, %q", c.name, rc, out)
		}
		if strings.Contains(out, c.hidden) {
			t.Fatalf("%s: the refusal prints the value: %q", c.name, out)
		}
	}
	addr, err := bech32.ConvertAndEncode("dendra", bytes.Repeat([]byte{7}, 20))
	if err != nil {
		t.Fatal(err)
	}
	off := addr[:12] + map[bool]string{true: "p", false: "q"}[addr[12] == 'q'] + addr[13:]
	var rc int
	if out := stderrOf(t, func() { rc = keysProvision(map[string]string{"id": "dm1x", "keydir": t.TempDir(), "wallet": off}) }); rc != exitRefused || !strings.Contains(out, off) {
		t.Fatalf("an address one character off: exit %d, %q", rc, out)
	}
}
