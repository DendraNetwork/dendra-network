package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/account"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

// TestNewcomerOnChain is the kit's driver of dendra/onchain-staging/dendra_newcomer_disposable_test.sh, which starts a
// disposable chain and sets DENDRA_NEWCOMER_E2E_*; it is skipped otherwise (the normal test run sets none). It judges
// nothing itself: it prints lines, which the script compares with what the chain holds. The newcomer is a fresh key
// with no coin and no account, on the settings a default install writes (wallet W, stake_max auto, auto_stake on).
//
// STEP=register is one registration attempt of the Registrar run_verb.go builds, with the account service of the
// bench behind Accounts: it asks for the account, then registers at the stake the chain requires then (0 during the
// welcome) with no payout while the stake is under identity.StakeHold.
//
// STEP=topup is one pass of the auto-stake (Registrar.TopUp): it stakes up to the role's minimum, and at the minimum
// writes the wallet as the payout (alignWhenDue).
//
// STEP=sweep is sweepWith (the `sweep` verb), without --yes when DENDRA_NEWCOMER_E2E_YES is not 1, with it otherwise.
func TestNewcomerOnChain(t *testing.T) {
	e := func(k string) string { return os.Getenv("DENDRA_NEWCOMER_E2E_" + k) }
	if e("NODE") == "" {
		t.Skip("the disposable chain's bench sets DENDRA_NEWCOMER_E2E_*")
	}
	dir := t.TempDir()
	conf := filepath.Join(dir, "dendra-miner.conf")
	text := fmt.Sprintf("network=bench\nmodels=m\nwallet=%s\n", e("WALLET"))
	if err := os.WriteFile(conf, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := config.Load(conf)
	if err != nil {
		t.Fatal(err)
	}
	if !s.AutoStake || !s.StakeAuto || s.Wallet != e("WALLET") {
		t.Fatalf("the default settings are not auto-stake on, stake_max auto, the wallet: %+v", s)
	}
	chaincli.Use(nil)
	chain := &chaincli.Chain{Node: e("NODE"), ChainID: e("CHAIN"), ID: e("KEY"), KeyDir: e("KEYRING_DIR"), Backend: "test"}
	r := &identity.Registrar{Chain: chain, ID: e("KEY"), Addr: e("ADDRESS"), EncPub: e("ENC"), Payout: s.Wallet,
		StakeMax: s.StakeMax, StakeAuto: s.StakeAuto, AutoStake: s.AutoStake, Role: registrationRole(s),
		Log: os.Stdout, Accounts: &account.Client{URL: e("ACCOUNT_URL")}}
	switch e("STEP") {
	case "register":
		st, why := r.Attempt()
		if why == "" {
			why = "-"
		}
		fmt.Printf("KIT_ATTEMPT %s %s\n", st, why)
	case "topup":
		fmt.Printf("KIT_TOPUP %s\n", r.TopUp())
	case "sweep":
		var out, errw bytes.Buffer
		code := sweepWith(chain, e("ADDRESS"), s, identity.AutoStakePolicy{}, e("YES") == "1", &out, &errw)
		for _, l := range strings.Split(strings.TrimRight(out.String()+errw.String(), "\n"), "\n") {
			fmt.Printf("KIT_SWEEP_LINE %s\n", l)
		}
		fmt.Printf("KIT_SWEEP_CODE %d\n", code)
	default:
		t.Fatalf("DENDRA_NEWCOMER_E2E_STEP is %q, not register, topup or sweep", e("STEP"))
	}
}
