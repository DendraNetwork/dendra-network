package identity

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cosmos/cosmos-sdk/types/bech32"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// The wallet of these cases: an account of 20 bytes this machine's key (address) is not.
var wallet = func() string {
	a, err := bech32.ConvertAndEncode("dendra", bytes.Repeat([]byte{7}, 20))
	if err != nil {
		panic(err)
	}
	return a
}()

// payoutChain is a fake dendrad whose registry is the file reg of its directory: create-miner and update-miner write
// it, with the payout address their --payout-address carries (none keeps the recorded one, as UpdateMiner does),
// unless the file refuse exists, in which case the transaction lands with code 5 and writes nothing.
func payoutChain(t *testing.T, record string) string {
	t.Helper()
	t.Setenv(chaincli.GasPriceEnv, "0.025udndr")
	hash := strings.Repeat("AB", 32)
	dir := fake(t, `D="$(dirname "$0")"
payout(){ p=""; prev=""; for a in "$@"; do [ "$prev" = "--payout-address" ] && p="$a"; prev="$a"; done; printf '%s' "$p"; }
case "$*" in
  "query jobs get-miner"*) if [ -f "$D/reg" ]; then cat "$D/reg"; else echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1; fi ;;
  "query jobs params"*) echo '{"params":{"min_stake":"1000"}}' ;;
  "status"*) echo '{"sync_info":{"latest_block_height":"6","latest_block_time":"2026-12-03T21:15:00Z","catching_up":false}}' ;;
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"5000"}]}' ;;
  "query tx"*) if [ -f "$D/refuse" ]; then echo '{"txhash":"`+hash+`","height":"7","code":5}'; else echo '{"txhash":"`+hash+`","height":"7","code":0}'; fi ;;
  "tx jobs create-miner"*|"tx jobs update-miner"*)
    if [ ! -f "$D/refuse" ]; then
      p="$(payout "$@")"
      if [ -z "$p" ] && [ -f "$D/reg" ]; then p="$(sed -n 's/.*"payout_address":"\([^"]*\)".*/\1/p' "$D/reg")"; fi
      c="`+address+`"; [ -f "$D/creator" ] && c="$(cat "$D/creator")"
      printf '{"miner":{"creator":"%s","operator":"`+address+`","region":"us","stake":"1000","payout_address":"%s"}}\n' "$c" "$p" > "$D/reg"
    fi
    echo '{"txhash":"`+hash+`","code":0}' ;;
  *) exit 9 ;;
esac`)
	if record != "" {
		if err := os.WriteFile(filepath.Join(dir, "reg"), []byte(record+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func payoutRegistrar(payout string, log *bytes.Buffer) *Registrar {
	return &Registrar{Chain: &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, ID: "dm1x", Addr: address,
		EncPub: "aa", Payout: payout, StakeMax: 1000, Log: log, Sleep: func(time.Duration) {}}
}

func record(creator, payout string) string {
	return `{"miner":{"creator":"` + creator + `","operator":"` + address + `","region":"us","stake":"1000","payout_address":"` + payout + `"}}`
}

func txCalls(t *testing.T, dir, sub string) []string {
	var out []string
	for _, c := range strings.Split(calls(t, dir), "\n") {
		if strings.HasPrefix(c, "tx jobs "+sub) {
			out = append(out, c)
		}
	}
	return out
}

// The registration carries the wallet: the record the chain writes pays it, and the line says the payee is a key this
// machine does not hold. Without a wallet the registration carries none and the line names this machine's key.
func TestRegistrationWritesTheWallet(t *testing.T) {
	var log bytes.Buffer
	dir := payoutChain(t, "")
	if st, why := payoutRegistrar(wallet, &log).Attempt(); st != Registered {
		t.Fatal(st, why, log.String())
	}
	sent := txCalls(t, dir, "create-miner")
	if len(sent) != 1 || !strings.Contains(sent[0], " --payout-address "+wallet+" ") {
		t.Fatalf("create-miner without the wallet: %q", sent)
	}
	if rec := Registry(&chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, "dm1x"); rec.PayoutAddress != wallet || rec.Payee() != wallet {
		t.Fatalf("the record pays %q", rec.Payee())
	}
	if !strings.Contains(log.String(), "pays this miner's income to "+wallet+", a key this machine does not hold") {
		t.Fatal(log.String())
	}

	log.Reset()
	dir = payoutChain(t, "")
	if st, why := payoutRegistrar("", &log).Attempt(); st != Registered {
		t.Fatal(st, why)
	}
	if sent := txCalls(t, dir, "create-miner"); len(sent) != 1 || strings.Contains(sent[0], "--payout-address") {
		t.Fatalf("a payout was sent with no wallet: %q", sent)
	}
	if !strings.Contains(log.String(), address+", this machine's key") {
		t.Fatal(log.String())
	}
}

// A record that pays another account gets one update-miner that writes the wallet, with the record's operator and
// region and a stake of 0, when this machine's key is its creator.
func TestUpdateMinerWritesTheWallet(t *testing.T) {
	for _, recorded := range []string{"", "dendra1" + strings.Repeat("x", 38)} {
		var log bytes.Buffer
		dir := payoutChain(t, record(address, recorded))
		if st, _ := payoutRegistrar(wallet, &log).Attempt(); st != Registered {
			t.Fatal(st)
		}
		sent := txCalls(t, dir, "update-miner")
		if len(sent) != 1 || !strings.Contains(sent[0], " --payout-address "+wallet+" ") || !strings.HasSuffix(sent[0], "-- dm1x "+address+" us 0") {
			t.Fatalf("recorded %q: update-miner %q", recorded, sent)
		}
		if len(txCalls(t, dir, "create-miner")) != 0 {
			t.Fatal("a registered miner registered again")
		}
		if rec := Registry(&chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, "dm1x"); rec.PayoutAddress != wallet {
			t.Fatalf("recorded %q: the record pays %q after the update", recorded, rec.Payee())
		}
		if !strings.Contains(log.String(), "a key this machine does not hold") {
			t.Fatal(log.String())
		}
	}
}

// Nothing is sent when there is nothing this machine may write: the wallet already recorded (in any case), no wallet
// (UpdateMiner cannot clear a payout), or a record whose creator is another key (only it changes the payout).
func TestUpdateMinerSendsNothingItShouldNot(t *testing.T) {
	other := "dendra1" + strings.Repeat("y", 38)
	cases := []struct {
		name, rec, payout, said string
	}{
		{"already", record(address, wallet), wallet, "a key this machine does not hold"},
		{"already-upper", record(address, strings.ToUpper(wallet)), wallet, "a key this machine does not hold"},
		{"no-wallet-keeps", record(address, other), "", "pays this miner's income to " + other},
		{"another-creator", record(other, ""), wallet, "only that key changes the payout"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var log bytes.Buffer
			dir := payoutChain(t, c.rec)
			if st, _ := payoutRegistrar(c.payout, &log).Attempt(); st != Registered {
				t.Fatal(st)
			}
			if strings.Contains(calls(t, dir), "tx jobs") {
				t.Fatalf("a transaction was sent: %q", calls(t, dir))
			}
			if !strings.Contains(log.String(), c.said) {
				t.Fatal(log.String())
			}
		})
	}
}

// An update-miner the chain does not execute leaves the record as it was, and the line says so: it is not taken as
// written, and the next reading sends it again.
func TestUpdateMinerRefusedIsSaid(t *testing.T) {
	var log bytes.Buffer
	dir := payoutChain(t, record(address, ""))
	if err := os.WriteFile(filepath.Join(dir, "refuse"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	r := payoutRegistrar(wallet, &log)
	r.Attempt()
	if !strings.Contains(log.String(), "payout not written -- the chain still pays "+address) {
		t.Fatal(log.String())
	}
	r.Attempt()
	if n := len(txCalls(t, dir, "update-miner")); n != 2 {
		t.Fatalf("%d update-miner after two readings", n)
	}
}

// The owner mode prepares its create-miner, and the operator's update-miner, with the wallet as payout_address, and
// says who is paid; without a wallet the text is the one it was.
func TestOwnerTransactionsCarryTheWallet(t *testing.T) {
	t.Setenv(chaincli.GasPriceEnv, "0.025udndr")
	owner := wallet
	dir := fake(t, `case "$*" in
  "query jobs get-miner"*) echo "Error: rpc error: code = NotFound desc = not found" >&2; exit 1 ;;
  "query jobs params"*) echo '{"params":{"min_stake":"1000"}}' ;;
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"5"}]}' ;;
  "tx simulate"*) echo '{"gas_info":{"gas_used":"1000"}}' ;;
  "tx jobs create-miner"*) echo '{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgCreateMiner","creator":"`+owner+`","miner_id":"dm1x"}]},"signatures":[]}' ;;
  "query auth account"*) echo '{"account":{"address":"`+owner+`","account_number":"5","sequence":"2"}}' ;;
  *) exit 9 ;;
esac`)
	var log bytes.Buffer
	w := &OwnerWait{Chain: &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, KeyDir: t.TempDir(), ID: "dm1x",
		Addr: address, Owner: owner, EncPub: "aa", Payout: wallet, StakeMax: 1000, Log: &log}
	if ok, _, _ := w.Pass(time.Unix(100, 0)); ok || w.Prepared == nil || !*w.Prepared {
		t.Fatal(log.String())
	}
	gen := txCalls(t, dir, "create-miner")
	if len(gen) != 2 {
		t.Fatalf("%d create-miner produced", len(gen))
	}
	for _, g := range gen {
		if !strings.Contains(g, " --payout-address "+wallet+" ") {
			t.Fatalf("an owner create-miner without the wallet: %q", g)
		}
	}
	if !strings.Contains(log.String(), "paid     : "+wallet) || strings.Contains(log.String(), "and is paid") {
		t.Fatal(log.String())
	}
}

// In owner mode the owner, written when no wallet is named, goes into the create-miner only: a record that already
// exists keeps the payout its owner chose, and neither the registered pass nor the operator's update-miner carries a
// --payout-address. A named wallet is prepared in both.
func TestOwnerFallbackLeavesAChosenPayout(t *testing.T) {
	t.Setenv(chaincli.GasPriceEnv, "0.025udndr")
	owner := wallet
	chosen := "dendra1" + strings.Repeat("y", 38)
	for _, c := range []struct {
		name, operator string
		named          bool
		updates        int
		carries        bool
	}{
		{"registered-fallback", address, false, 0, false},
		{"registered-named", address, true, 2, true},
		{"operator-fallback", owner, false, 2, false},
		{"operator-named", owner, true, 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := `{"miner":{"creator":"` + owner + `","operator":"` + c.operator + `","region":"us","stake":"1000","payout_address":"` + chosen + `"}}`
			dir := fake(t, `case "$*" in
  "query jobs get-miner"*) echo '`+rec+`' ;;
  "query bank balances"*) echo '{"balances":[{"denom":"udndr","amount":"5"}]}' ;;
  "tx simulate"*) echo '{"gas_info":{"gas_used":"1000"}}' ;;
  "tx jobs update-miner"*) echo '{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgUpdateMiner","creator":"`+owner+`","miner_id":"dm1x"}]},"signatures":[]}' ;;
  "query auth account"*) echo '{"account":{"address":"`+owner+`","account_number":"5","sequence":"2"}}' ;;
  *) exit 9 ;;
esac`)
			var log bytes.Buffer
			w := &OwnerWait{Chain: &chaincli.Chain{ChainID: "bench-1", ID: "dm1x", Backend: "test"}, KeyDir: t.TempDir(), ID: "dm1x",
				Addr: address, Owner: owner, EncPub: "aa", Payout: wallet, PayoutNamed: c.named, StakeMax: 1000, Log: &log}
			w.Pass(time.Unix(100, 0))
			sent := txCalls(t, dir, "update-miner")
			if len(sent) != c.updates {
				t.Fatalf("%d update-miner prepared, want %d:\n%s", len(sent), c.updates, log.String())
			}
			for _, s := range sent {
				if strings.Contains(s, "--payout-address") != c.carries {
					t.Fatalf("update-miner %q: carries a payout %v, want %v", s, !c.carries, c.carries)
				}
			}
		})
	}
}

// The payee line says when this machine's key created the miner: a wallet then protects the income only while the
// machine is safe, since the creator changes the payout and deletes the miner.
func TestPayeeLineSaysTheCreatorsPower(t *testing.T) {
	other := "dendra1" + strings.Repeat("y", 38)
	mine := PayeeLine("dm1x", Registration{State: RegistryPresent, Creator: address, Operator: address, PayoutAddress: wallet}, address)
	if !strings.Contains(mine, "a key this machine does not hold. But this machine's key created the miner") || !strings.Contains(mine, "--owner") {
		t.Fatal(mine)
	}
	owned := PayeeLine("dm1x", Registration{State: RegistryPresent, Creator: other, Operator: address, PayoutAddress: wallet}, address)
	if strings.Contains(owned, "created the miner") || !strings.Contains(owned, "a key this machine does not hold.") {
		t.Fatal(owned)
	}
}
