package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/netsig/netsigtest"
)

// TestWalletOnChain is the kit's driver of dendra/onchain-staging/dendra_wallet_owner_disposable_test.sh, which starts a
// disposable chain and sets DENDRA_WALLET_E2E_*; it is skipped otherwise. It judges nothing itself: it prints lines,
// which the script compares with the chain's.
//
// STEP=wait is one pass of the owner mode's wait, as run_verb.go runs it, for the machine key ADDRESS of the miner the
// wallet OWNER owns (MinerID(OWNER)), paid to the wallet: it prepares the transaction the wallet signs (create-miner
// for a miner absent, update-miner for a record whose operator is another key) in KEYDIR.
//
// STEP=sign is `dendra-miner wallet sign` itself (walletSignCLI), on the settings an owner-mode install writes (owner
// and wallet the same address) and a network file signed with the test key, on this process's terminal: the script
// gives it a pseudo-terminal and types "yes" and the 24 words on it, as an owner would.
//
// STEP=stake is `dendra-miner stake read` (stakeRead) with the machine key: the stake it reads, who created the miner, and
// whether this key can move the stake. dendra_wallet_operator_disposable_test.sh uses it, with STEP=wait.
func TestWalletOnChain(t *testing.T) {
	e := func(k string) string { return os.Getenv("DENDRA_WALLET_E2E_" + k) }
	if e("NODE") == "" {
		t.Skip("the disposable chain's bench sets DENDRA_WALLET_E2E_*")
	}
	stakeMax, err := strconv.ParseUint(e("STAKE_MAX"), 10, 64)
	if err != nil || stakeMax == 0 {
		t.Fatal("DENDRA_WALLET_E2E_STAKE_MAX is not a positive integer")
	}
	owner := e("OWNER")
	mid, err := identity.MinerID(owner)
	if err != nil {
		t.Fatal(err)
	}
	switch e("STEP") {
	case "wait":
		chaincli.Use(nil)
		chain := &chaincli.Chain{Node: e("NODE"), ChainID: e("CHAIN"), ID: mid, KeyDir: e("KEYRING_DIR"), Backend: "test"}
		w := &identity.OwnerWait{Chain: chain, KeyDir: e("KEYDIR"), ID: mid, Addr: e("ADDRESS"), Owner: owner, PayoutNamed: true,
			Payout: payoutOf(owner, owner, os.Stdout), EncPub: e("ENC"), StakeMax: stakeMax, Log: os.Stdout}
		mining, r, phase := w.Pass(time.Now())
		prepared := "-"
		if w.Prepared != nil {
			prepared = strconv.FormatBool(*w.Prepared)
		}
		fmt.Printf("KIT_WAIT %v %s %s\n", mining, prepared, strings.ReplaceAll(phase, " ", "_"))
		fmt.Printf("KIT_RECORD %s %s %s %s\n", r.State, dash(r.Creator), dash(r.Operator), dash(r.PayoutAddress))
	case "stake":
		chaincli.Use(nil)
		chain := &chaincli.Chain{Node: e("NODE"), ChainID: e("CHAIN"), ID: mid, KeyDir: e("KEYRING_DIR"), Backend: "test"}
		var out bytes.Buffer
		var doc stakeDoc
		if rc := stakeRead(chain, e("ADDRESS"), &config.Settings{}, e("KEYDIR"), &out); rc != exitStopped {
			t.Fatalf("stake read ends with %d: %s", rc, out.String())
		}
		if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		stake := "-"
		if doc.Stake != nil {
			stake = strconv.FormatUint(*doc.Stake, 10)
		}
		fmt.Printf("KIT_STAKE %s %s %v\n", stake, dash(doc.Creator), doc.CanSign)
	case "sign":
		dir := t.TempDir()
		conf := filepath.Join(dir, "dendra-miner.conf")
		nets := filepath.Join(dir, "networks")
		if err := os.MkdirAll(nets, 0o700); err != nil {
			t.Fatal(err)
		}
		settings := fmt.Sprintf("network=bench\nmodels=m\nowner=%s\nwallet=%s\nstake_max=%d\n", owner, owner, stakeMax)
		decl := fmt.Sprintf("chain_id=%s\nnode=%s\nrelay=https://relay.invalid\nmin_gas_price=%s\n", e("CHAIN"), e("NODE"), e("PRICE"))
		if err := os.WriteFile(conf, []byte(settings), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nets, "bench.conf"), []byte(decl), 0o644); err != nil {
			t.Fatal(err)
		}
		netsigtest.Sign(t, nets, "bench")
		keyring := e("KEYRING_DIR")
		rc := walletSignCLI([]string{"--config", conf, "--networks", nets, "--keydir", e("KEYDIR")}, func(k string) string {
			if k == "DENDRA_KEYRING_DIR" {
				return keyring
			}
			return ""
		})
		fmt.Printf("KIT_SIGN %d\n", rc)
	default:
		t.Fatalf("DENDRA_WALLET_E2E_STEP is %q, not wait, stake or sign", e("STEP"))
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
