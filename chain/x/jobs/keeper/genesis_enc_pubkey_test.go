package keeper_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// encPubkeyRefused are keys CreateMiner refuses (types.ValidEncPubkey): absent, of a length next to 32 bytes
// or far from it, not hex, of an odd number of digits, prefixed or padded: nothing is normalised.
var encPubkeyRefused = []struct{ name, key string }{
	{"absent", ""},
	{"16 bytes", strings.Repeat("ab", 16)},
	{"31 bytes", strings.Repeat("ab", 31)},
	{"33 bytes", strings.Repeat("ab", 33)},
	{"64 bytes", strings.Repeat("ab", 64)},
	{"96 bytes", strings.Repeat("ab", 96)},
	{"not hex", strings.Repeat("zz", 32)},
	{"odd digits", strings.Repeat("ab", 32) + "a"},
	{"0x prefix", "0x" + strings.Repeat("ab", 32)},
	{"surrounding space", " " + strings.Repeat("ab", 32)},
}

// An imported miner is held to the encryption key CreateMiner requires on the import path that cannot be
// skipped: InitChain calls InitGenesis and never GenesisState.Validate (keeper/genesis.go). The refusal
// stores nothing of the miner.
func TestInitGenesisRequiresTheMinerEncPubkey(t *testing.T) {
	for _, tc := range encPubkeyRefused {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			m := registeredMiner(t, 0x61, 0)
			m.EncPubkey = tc.key
			err := f.keeper.InitGenesis(f.ctx, types.GenesisState{Params: keeper.RedundantTestParams(), MinerMap: []types.Miner{m}})
			require.ErrorContains(t, err, "enc_pubkey")
			has, err := f.keeper.Miner.Has(f.ctx, m.MinerId)
			require.NoError(t, err)
			require.False(t, has, "the miner is not imported")
		})
	}
	f := initFixture(t)
	m := registeredMiner(t, 0x61, 0)
	m.EncPubkey = testEncPubkey
	require.NoError(t, keeper.InitGenesisButForTheMode(t, f.keeper, f.ctx, types.GenesisState{Params: keeper.RedundantTestParams(), MinerMap: []types.Miner{m}}),
		"the same miner with a well-formed key is imported")
	got, err := f.keeper.Miner.Get(f.ctx, m.MinerId)
	require.NoError(t, err)
	require.Equal(t, testEncPubkey, got.EncPubkey)
}
