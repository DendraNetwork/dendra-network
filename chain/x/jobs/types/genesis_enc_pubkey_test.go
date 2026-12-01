package types_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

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

// A genesis writes the registry without the message path, so a miner it imports is held to the encryption
// key CreateMiner requires: present, hex, 32 bytes. Without it the client has nothing on chain to check the
// relay's key against, for every job that miner serves.
func TestGenesisValidateRequiresTheMinerEncPubkey(t *testing.T) {
	good := minerEntry(t, 0x61)
	good.EncPubkey = strings.Repeat("ab", 32)
	require.NoError(t, (&types.GenesisState{Params: types.DefaultParams(), MinerMap: []types.Miner{good}}).Validate(),
		"a miner with a well-formed key is accepted")
	for _, tc := range encPubkeyRefused {
		t.Run(tc.name, func(t *testing.T) {
			bad := good
			bad.EncPubkey = tc.key
			err := (&types.GenesisState{Params: types.DefaultParams(), MinerMap: []types.Miner{bad}}).Validate()
			require.ErrorContains(t, err, "enc_pubkey")
		})
	}
}

// ValidEncPubkey is the rule of encoding/hex.DecodeString at 32 bytes, the one CreateMiner applied before it was
// shared (d60ce9b): upper and mixed case are accepted, nothing is stripped or normalised. Widening it (a 0x
// prefix stripped) or narrowing it (upper case refused) would make two binaries disagree on the same
// registration, so both directions are pinned here.
func TestValidEncPubkeyKeepsTheRuleOfCreateMiner(t *testing.T) {
	for _, ok := range []string{strings.Repeat("ab", 32), strings.Repeat("AB", 32), strings.Repeat("aB", 32), strings.Repeat("09", 32)} {
		require.Truef(t, types.ValidEncPubkey(ok), "accepted: %q", ok)
	}
	for _, tc := range encPubkeyRefused {
		require.Falsef(t, types.ValidEncPubkey(tc.key), "refused (%s): %q", tc.name, tc.key)
	}
}
