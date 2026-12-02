package app

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	"github.com/stretchr/testify/require"
)

// TestMainnetGenesisFixtureForTheGuard writes the genesis that BuildMainnetGenesis makes from the test table of
// newMainnetFixture, for the bench of the mainnet genesis guard (development repository), which fabricates its
// faulty geneses from it. It runs only when DENDRA_MAINNET_GENESIS_OUT names the file to write. Every value in
// it is a test value of the fixture, never a value of the mainnet.
func TestMainnetGenesisFixtureForTheGuard(t *testing.T) {
	out := os.Getenv("DENDRA_MAINNET_GENESIS_OUT")
	if out == "" {
		t.Skip("DENDRA_MAINNET_GENESIS_OUT is not set")
	}
	f := newMainnetFixture(t)
	gen, err := f.build(t)
	require.NoError(t, err)
	// Its gentxs collected, as the genesis the guard judges at launch: the validator pocket's MsgCreateValidator,
	// then the treasury's MsgDelegate of the table's genesis bond, which the guard judges against its table.
	gen = f.withGenTxs(t, gen, f.genTxs(t, ed25519.GenPrivKeyFromSecret([]byte("mainnet test consensus")))...)
	require.NoError(t, f.verify(t, gen, true), "the fixture with its gentxs must pass the builder's own verification")
	require.NoError(t, gen.SaveAs(out))
	// The conversion list the genesis credits, byte for byte, so the bench can recount it.
	if listOut := os.Getenv("DENDRA_MAINNET_LIST_OUT"); listOut != "" {
		require.NoError(t, os.WriteFile(listOut, f.inputs(t).List, 0o600))
	}
	// The module accounts this binary declares, address to name: the guard refuses a season list that credits
	// one, and its bench checks that the guard knows every one of them.
	if modulesOut := os.Getenv("DENDRA_MAINNET_MODULES_OUT"); modulesOut != "" {
		bz, err := json.Marshal(moduleAccountNames())
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(modulesOut, bz, 0o600))
	}
}
