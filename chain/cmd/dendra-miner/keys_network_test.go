package main

import (
	"errors"
	"os"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
)

// `keys provision` started on its own, with neither DENDRA_NODE nor DENDRA_CHAIN_ID in its environment (an
// operator who follows the compose file), pins the chain and the node the network file declares, as `run`
// does (run_verb.go::legacyEnv): main.go::applyNetwork sets both before the verb runs, and provisionChain
// reads what it set. Without that step the same call refuses: nothing names the chain.
func TestKeysProvisionPinsTheDeclaredChainWithoutEnvironment(t *testing.T) {
	pointVerbsAt(t, "chain_id=dendra-9\nnode=tcp://127.0.0.1:1\nrelay=https://relay.invalid\n")
	if _, _, err := provisionChain(); !errors.Is(err, chaincli.ErrChainID) {
		t.Fatalf("before the network is applied: %v, want the chain id refusal", err)
	}
	if err := applyNetwork("keys"); err != nil {
		t.Fatal(err)
	}
	node, id, err := provisionChain()
	if err != nil {
		t.Fatal(err)
	}
	if id != "dendra-9" || node != "tcp://127.0.0.1:1" {
		t.Fatalf("provision pinned chain %q on node %q, want the declared dendra-9 on tcp://127.0.0.1:1", id, node)
	}
	for _, k := range []string{config.ChainIDEnv, config.NodeEnv} {
		_ = os.Unsetenv(k)
	}
}
