package identity

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// TestPayoutOnChain is the kit's driver of dendra/onchain-staging/dendra_wallet_pay_disposable_test.sh, which starts a
// disposable chain and sets DENDRA_PAYOUT_E2E_*; it is skipped otherwise. The Registrar is run_verb.go's, with the
// wallet as Payout, over the real dendrad and its keyring: one registration attempt (create-miner --payout-address for
// a miner absent, update-miner --payout-address for a record that pays another account), then the record as the kit
// reads it. It prints one line each and judges nothing itself: the script compares the lines with the chain's.
func TestPayoutOnChain(t *testing.T) {
	e := func(k string) string { return os.Getenv("DENDRA_PAYOUT_E2E_" + k) }
	if e("NODE") == "" {
		t.Skip("the disposable chain's bench sets DENDRA_PAYOUT_E2E_*")
	}
	stakeMax, err := strconv.ParseUint(e("STAKE_MAX"), 10, 64)
	if err != nil || stakeMax == 0 {
		t.Fatal("DENDRA_PAYOUT_E2E_STAKE_MAX is not a positive integer")
	}
	chaincli.Use(nil)
	chain := &chaincli.Chain{Node: e("NODE"), ChainID: e("CHAIN"), ID: e("KEY"), KeyDir: e("KEYRING_DIR"), Backend: "test"}
	r := &Registrar{Chain: chain, ID: e("KEY"), Addr: e("ADDRESS"), EncPub: e("ENC"), Payout: e("PAYOUT"),
		StakeMax: stakeMax, Log: os.Stdout}
	st, why := r.Attempt()
	if why == "" {
		why = "-"
	}
	fmt.Printf("KIT_ATTEMPT %s %s\n", st, why)
	rec := Registry(chain, e("KEY"))
	payout := rec.PayoutAddress
	if payout == "" {
		payout = "-"
	}
	fmt.Printf("KIT_RECORD %s %s %s\n", rec.State, payout, rec.Payee())
}
