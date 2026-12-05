package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

const ownerChain = `case "$*" in
  "tx simulate"*) echo '{"gas_info":{"gas_used":"1000"}}' ;;
  "tx jobs update-miner"*) echo '{"body":{"messages":[{"@type":"/dendra.jobs.v1.MsgUpdateMiner","creator":"` + address + `","miner_id":"dm1x"}]},"signatures":[]}' ;;
  "query auth account"*) echo '{"account":{"address":"` + address + `","account_number":"5","sequence":"2"}}' ;;
  *) exit 9 ;;
esac`

// The owner's transaction is signed offline, so its fee is in the unsigned file the kit prepares: the
// update-miner the chain never exempts carries the declared price (G51).
func TestOwnerTransactionCarriesTheGasPrice(t *testing.T) {
	t.Setenv(chaincli.GasPriceEnv, "0.0025udndr")
	dir := fake(t, ownerChain)
	keydir := t.TempDir()
	c := &chaincli.Chain{ChainID: "dendra", ID: "dm1x", Backend: "test"}
	ok, text := OwnerPrepare(c, keydir, "update-miner", []string{"dm1x", address, "eu", "0"}, address, "dm1x", nil, "")
	if !ok {
		t.Fatal(text)
	}
	generated := 0
	for _, call := range strings.Split(strings.TrimSpace(calls(t, dir)), "\n") {
		if strings.HasPrefix(call, "tx jobs update-miner") {
			generated++
			if !strings.Contains(call, " --gas-prices 0.0025udndr ") {
				t.Fatalf("an owner transaction was produced without the price: %q", call)
			}
		}
	}
	if generated != 2 || !strings.Contains(text, "--gas-prices 0.0025udndr") {
		t.Fatalf("generated %d, procedure:\n%s", generated, text)
	}
}

// Outside the running testnet an owner transaction without a declared price is not prepared, and the CLI
// does not run.
func TestOwnerTransactionRefusedWithoutAPrice(t *testing.T) {
	t.Setenv(chaincli.GasPriceEnv, "")
	dir := fake(t, ownerChain)
	keydir := t.TempDir()
	c := &chaincli.Chain{ChainID: "dendra", ID: "dm1x", Backend: "test"}
	ok, text := OwnerPrepare(c, keydir, "update-miner", []string{"dm1x", address, "eu", "0"}, address, "dm1x", nil, "")
	if ok || !strings.Contains(text, chaincli.GasPriceEnv) {
		t.Fatalf("prepared without a price: %v\n%s", ok, text)
	}
	if calls(t, dir) != "" {
		t.Fatalf("the CLI ran: %q", calls(t, dir))
	}
	if _, err := os.Stat(filepath.Join(keydir, OwnerTxFile["update-miner"])); !os.IsNotExist(err) {
		t.Fatal("an unsigned transaction was written")
	}
}

// On the running testnet the owner transaction is what it was: no fee.
func TestOwnerTransactionOnTheTestnetPaysNothing(t *testing.T) {
	t.Setenv(chaincli.GasPriceEnv, "")
	dir := fake(t, ownerChain)
	c := &chaincli.Chain{ChainID: "dendra-testnet", ID: "dm1x", Backend: "test"}
	if ok, text := OwnerPrepare(c, t.TempDir(), "update-miner", []string{"dm1x", address, "eu", "0"}, address, "dm1x", nil, ""); !ok {
		t.Fatal(text)
	}
	if strings.Contains(calls(t, dir), "--gas-prices") {
		t.Fatalf("a fee on the testnet: %q", calls(t, dir))
	}
}
