package types_test

import (
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// A genesis writes the registry without the message path, so it is held to what CreateMiner and UpdateMiner
// accept for the operator and the payout address.
func TestGenesisMinerAccountsAreAccountsOfTheChain(t *testing.T) {
	m := minerEntry(t, 0x31)
	other := accountAddress(t, []byte(strings.Repeat("p", 20)))
	_, bz, err := bech32.DecodeAndConvert(other)
	require.NoError(t, err)
	foreign, err := bech32.ConvertAndEncode("cosmos", bz)
	require.NoError(t, err)

	ok := m
	ok.Operator = other
	ok.PayoutAddress = other
	require.NoError(t, (&types.GenesisState{Params: types.DefaultParams(), MinerMap: []types.Miner{ok}}).Validate())
	require.NoError(t, (&types.GenesisState{Params: types.DefaultParams(), MinerMap: []types.Miner{m}}).Validate(),
		"no operator and no payout address declared: accepted, as before the field existed")

	cases := []struct {
		name  string
		edit  func(*types.Miner)
		match string
	}{
		{"payout not an address", func(x *types.Miner) { x.PayoutAddress = "dendra1nothing" }, "payout_address"},
		{"payout of another prefix", func(x *types.Miner) { x.PayoutAddress = foreign }, "payout_address"},
		{"payout in upper case", func(x *types.Miner) { x.PayoutAddress = strings.ToUpper(other) }, "payout_address"},
		{"payout at a module account", func(x *types.Miner) {
			x.PayoutAddress = accountAddress(t, authtypes.NewModuleAddress("emission"))
		}, "the account of module emission"},
		{"payout of one byte", func(x *types.Miner) { x.PayoutAddress = accountAddress(t, []byte{7}) }, "holds 1 bytes"},
		{"operator not an address", func(x *types.Miner) { x.Operator = "op" }, "operator"},
		{"operator with an empty payload", func(x *types.Miner) { x.Operator = accountAddress(t, []byte{}) }, "operator"},
		{"payout with a payload over 255 bytes", func(x *types.Miner) {
			x.PayoutAddress = accountAddress(t, []byte(strings.Repeat("x", 256)))
		}, "payout_address"},
		{"operator of another prefix", func(x *types.Miner) { x.Operator = foreign }, "operator"},
		{"operator in upper case", func(x *types.Miner) { x.Operator = strings.ToUpper(other) }, "operator"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bad := m
			tc.edit(&bad)
			err := (&types.GenesisState{Params: types.DefaultParams(), MinerMap: []types.Miner{bad}}).Validate()
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.match)
		})
	}
}
