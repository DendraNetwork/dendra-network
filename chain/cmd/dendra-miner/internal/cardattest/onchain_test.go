package cardattest_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/cardattest"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hwsend"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

// TestRegistrarOnChain is the kit's driver of dendra/onchain-staging/dendra_attestor_disposable_test.sh, which starts a
// disposable chain and an attestor binary and sets DENDRA_CARDATTEST_E2E_*; it is skipped otherwise. The client is
// cardattest.Open's and the Registrar is run_verb.go's, over the real dendrad, its keyring and the attestor's HTTP:
// one request first, then one registration attempt, then the registry as the kit reads it. It prints one line each
// and judges nothing itself: the script compares the lines.
func TestRegistrarOnChain(t *testing.T) {
	e := func(k string) string { return os.Getenv("DENDRA_CARDATTEST_E2E_" + k) }
	if e("NODE") == "" {
		t.Skip("the disposable chain's bench sets DENDRA_CARDATTEST_E2E_*")
	}
	stakeMax, err := strconv.ParseUint(e("STAKE_MAX"), 10, 64)
	if err != nil || stakeMax == 0 {
		t.Fatal("DENDRA_CARDATTEST_E2E_STAKE_MAX is not a positive integer")
	}
	// The reader's file, as internal/hw writes it: one card, read now.
	hw := t.TempDir()
	detail := fmt.Sprintf(`{"at":%d,"cards_state":"read","machine":"bench","host":{},"cards":[{"fingerprint":"%s",`+
		`"name":"NVIDIA GeForce RTX 3060","memory_total_mb":12288,"vbios":"00.00.00.00.00"}]}`, time.Now().Unix(), e("FP"))
	if err := os.WriteFile(filepath.Join(hw, hwsend.DetailName), []byte(detail), 0600); err != nil {
		t.Fatal(err)
	}
	chaincli.Use(nil)
	chain := &chaincli.Chain{Node: e("NODE"), ChainID: e("CHAIN"), ID: e("KEY"), KeyDir: e("KEYRING_DIR"), Backend: "test"}
	env := map[string]string{cardattest.URLEnv: e("URL"), hwsend.DetailDirEnv: hw}
	client := cardattest.Open(env, chain, e("ADDRESS"), t.TempDir())
	fmt.Printf("KIT_ASK %s\n", client.Ask().Outcome)
	r := &identity.Registrar{Chain: chain, ID: e("KEY"), Addr: e("ADDRESS"), EncPub: e("ENC"), StakeMax: stakeMax,
		Log: os.Stdout, Attest: client}
	st, why := r.Attempt()
	if why == "" {
		why = "-"
	}
	fmt.Printf("KIT_ATTEMPT %s %s\n", st, why)
	rec := identity.Registry(chain, e("KEY"))
	fmt.Printf("KIT_REGISTRY %s %d\n", rec.State, rec.Stake)
}
