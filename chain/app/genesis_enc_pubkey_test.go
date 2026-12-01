package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// A genesis that imports a miner without the encryption key CreateMiner requires is refused by InitChain
// itself, on the import path the chain cannot skip (x/jobs/keeper/genesis.go::InitGenesis), whether or not
// validate-genesis was run on it. The same genesis with the key starts.
func TestInitChainRefusesAMinerWithoutEncPubkey(t *testing.T) {
	state, _ := guardGenesis(t)
	codecApp := newGuardApp(t, dbm.NewMemDB())
	defer codecApp.Close()
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = 0x71 + byte(i)
	}
	creator := sdk.AccAddress(raw).String()
	id, err := jobstypes.DeriveMinerID(raw)
	require.NoError(t, err)
	with := func(key string) []byte {
		var genesis map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(state, &genesis))
		var jobs jobstypes.GenesisState
		codecApp.AppCodec().MustUnmarshalJSON(genesis[jobstypes.ModuleName], &jobs)
		jobs.MinerMap = append(jobs.MinerMap, jobstypes.Miner{MinerId: id, Creator: creator, Operator: creator, EncPubkey: key})
		genesis[jobstypes.ModuleName] = codecApp.AppCodec().MustMarshalJSON(&jobs)
		out, err := json.Marshal(genesis)
		require.NoError(t, err)
		return out
	}
	// x/jobs/module/module.go::InitGenesis panics on the keeper's error, and InitChain returns the other ones:
	// both are a refusal.
	initChain := func(key string) (err error) {
		node := newGuardApp(t, dbm.NewMemDB())
		defer node.Close()
		defer func() {
			if p := recover(); p != nil {
				err = fmt.Errorf("%v", p)
			}
		}()
		return initGuardChain(node, guardChainID, guardStart, 1, with(key))
	}
	for _, key := range []string{"", strings.Repeat("ab", 31), strings.Repeat("ab", 33)} {
		require.ErrorContains(t, initChain(key), "enc_pubkey", "a miner imported with the key %q", key)
	}
	require.NoError(t, initChain(strings.Repeat("ab", 32)), "the same genesis with a well-formed key starts")
}
