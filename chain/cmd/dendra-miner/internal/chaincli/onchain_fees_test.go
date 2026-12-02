package chaincli

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// TestFeesOnChain is the kit's side of dendra/onchain-staging/dendra_frais_gaz_disposable_test.sh: it signs one
// message through this package's own Tx (the fee rule of TxRetry, the price of GasPrice) against the bench's
// disposable node, then waits for its block with Fate. It is skipped unless the bench sets DENDRA_FEES_E2E_NODE.
//
//	DENDRA_FEES_E2E_NODE, _CHAIN_ID, _KEYRING_DIR, _ID   the node, the chain, the keyring and the key signed with
//	DENDRA_FEES_E2E_SUB                                  the message (a `tx jobs` sub-command)
//	DENDRA_FEES_E2E_POS, DENDRA_FEES_E2E_FLAGS           JSON arrays of strings: positionals and flags
//
// The price is DENDRA_MIN_GAS_PRICES, read by Tx as in production. The call prints one line,
// FEES_E2E_REPORT {"out":..,"err":..,"height":..,"executed":..}, which the bench reads.
func TestFeesOnChain(t *testing.T) {
	node := os.Getenv("DENDRA_FEES_E2E_NODE")
	if node == "" {
		t.Skip("DENDRA_FEES_E2E_NODE not set: run by dendra_frais_gaz_disposable_test.sh")
	}
	var pos, flags []string
	for name, dst := range map[string]*[]string{"DENDRA_FEES_E2E_POS": &pos, "DENDRA_FEES_E2E_FLAGS": &flags} {
		if v := os.Getenv(name); v != "" {
			if err := json.Unmarshal([]byte(v), dst); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
	}
	r, err := NewRunner()
	if err != nil {
		t.Fatal(err)
	}
	Use(r)
	c := &Chain{Node: node, ChainID: os.Getenv("DENDRA_FEES_E2E_CHAIN_ID"), ID: os.Getenv("DENDRA_FEES_E2E_ID"),
		KeyDir: os.Getenv("DENDRA_FEES_E2E_KEYRING_DIR"), Backend: "test"}
	out, err := c.Tx(os.Getenv("DENDRA_FEES_E2E_SUB"), pos, flags)
	e := ""
	if err != nil {
		e = err.Error()
	}
	var height uint64
	executed := false
	if _, code, ok := Transaction(out); ok && code == 0 {
		height, executed = c.Fate(out)
	}
	b, _ := json.Marshal(map[string]any{"out": out, "err": e, "height": height, "executed": executed})
	fmt.Printf("FEES_E2E_REPORT %s\n", b)
}
