package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// TestSettlementOnChain is the kit's driver of dendra/onchain-staging/dendra_kit_settle_disposable_test.sh, which
// starts a disposable chain and sets DENDRA_KIT_SETTLE_E2E_*; it is skipped otherwise (the normal test run sets none).
// One run is one start of the kit's settlement task (settlement.go::settlementTask) on the state directory it names:
// a single turn, then the context ends, as a restart of the service runs it. It judges nothing itself: the script
// reads the chain, the budget file and the attempt markers the turn left behind.
func TestSettlementOnChain(t *testing.T) {
	e := func(k string) string { return os.Getenv("DENDRA_KIT_SETTLE_E2E_" + k) }
	if e("NODE") == "" {
		t.Skip("the disposable chain's bench sets DENDRA_KIT_SETTLE_E2E_*")
	}
	chaincli.Use(nil)
	m := &miner{id: e("KEY"), address: e("ADDRESS"), dir: e("DIR"), epochAt: time.Now(), done: map[string]bool{}, mainnetWork: true}
	m.chain.Chain = chaincli.Chain{Node: e("NODE"), ChainID: e("CHAIN"), ID: e("KEY"), KeyDir: e("KEYRING_DIR"), Backend: "test"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := settlementTask(m).Run(ctx, func() {}); err != nil {
		t.Fatal(err)
	}
	fmt.Println("KIT_SETTLE_TURN done")
}
