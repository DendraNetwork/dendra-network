package keeper_test

import (
	"strings"
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The Creator alone declares a payout address, UpdateMiner keeps what the message leaves empty,
// and the operator is an account of this chain.

func payoutTestAccount(t *testing.T, f *fixture, seed string) string {
	t.Helper()
	addr, err := f.addressCodec.BytesToString([]byte(seed + strings.Repeat("_", 20-len(seed))))
	require.NoError(t, err)
	return addr
}

func TestCreateMinerStoresThePayoutAddress(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator := payoutTestAccount(t, f, "cold owner")
	operator := payoutTestAccount(t, f, "hot operator")
	payee := payoutTestAccount(t, f, "payee")

	_, err := srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: deriveIDFor(t, f, creator),
		Operator: operator, Stake: 1000, PayoutAddress: payee})
	require.NoError(t, err)
	m, err := f.keeper.Miner.Get(f.ctx, deriveIDFor(t, f, creator))
	require.NoError(t, err)
	require.Equal(t, payee, m.PayoutAddress)
	require.Equal(t, operator, m.Operator)

	other := payoutTestAccount(t, f, "plain miner")
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: other, MinerId: deriveIDFor(t, f, other), Stake: 1000})
	require.NoError(t, err)
	m, err = f.keeper.Miner.Get(f.ctx, deriveIDFor(t, f, other))
	require.NoError(t, err)
	require.Empty(t, m.PayoutAddress, "no declaration: the operator is paid, as before the field existed")
	require.Equal(t, other, m.Operator)
}

// A registration with no operator takes the signer's canonical spelling, whatever spelling the message gives.
func TestCreateMinerDefaultOperatorIsCanonical(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator := payoutTestAccount(t, f, "upper creator")
	_, err := srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: strings.ToUpper(creator), MinerId: deriveIDFor(t, f, creator), Stake: 1000})
	require.NoError(t, err)
	m, err := f.keeper.Miner.Get(f.ctx, deriveIDFor(t, f, creator))
	require.NoError(t, err)
	require.Equal(t, creator, m.Operator)
}

func TestCreateMinerRefusesAnAccountOfAnotherForm(t *testing.T) {
	f := initFixture(t)
	creator := payoutTestAccount(t, f, "creator")
	good := payoutTestAccount(t, f, "good")
	_, bz, err := bech32.DecodeAndConvert(good)
	require.NoError(t, err)
	foreign, err := bech32.ConvertAndEncode("elsewhere", bz) // a prefix the fixture's codec does not use
	require.NoError(t, err)
	oneByte, err := f.addressCodec.BytesToString([]byte{7})
	require.NoError(t, err)

	cases := []struct {
		name               string
		operator, payout   string
		wantField, wantMsg string
	}{
		{"operator not an address", "not-an-address", "", "operator", "not an account address"},
		{"operator of another prefix", foreign, "", "operator", "not an account address"},
		{"operator in upper case", strings.ToUpper(good), "", "operator", "canonical"},
		{"payout not an address", "", "dendra1nothing", "payout_address", "not an account address"},
		{"payout of another prefix", "", foreign, "payout_address", "not an account address"},
		{"payout in upper case", "", strings.ToUpper(good), "payout_address", "canonical"},
		{"payout of one byte", "", oneByte, "payout_address", "holds 1 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := keeper.NewMsgServerImpl(f.keeper)
			_, err := srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: deriveIDFor(t, f, creator),
				Operator: tc.operator, Stake: 1000, PayoutAddress: tc.payout})
			require.ErrorIs(t, err, sdkerrors.ErrInvalidAddress)
			require.Contains(t, err.Error(), tc.wantField)
			require.Contains(t, err.Error(), tc.wantMsg)
			has, err := f.keeper.Miner.Has(f.ctx, deriveIDFor(t, f, creator))
			require.NoError(t, err)
			require.False(t, has, "a refused registration stores nothing")
		})
	}
}

func TestUpdateMinerPayoutAddressIsTheCreatorsAndEmptyKeeps(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator := payoutTestAccount(t, f, "cold owner")
	operator := payoutTestAccount(t, f, "hot operator")
	first := payoutTestAccount(t, f, "first payee")
	second := payoutTestAccount(t, f, "second payee")
	id := deriveIDFor(t, f, creator)
	_, err := srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: id, Operator: operator,
		Stake: 1000, PayoutAddress: first})
	require.NoError(t, err)
	get := func() types.Miner {
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		return m
	}

	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: operator, MinerId: id, PayoutAddress: operator})
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the operator key cannot redirect the pay")
	require.Equal(t, first, get().PayoutAddress)

	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: creator, MinerId: id, Region: "eu"})
	require.NoError(t, err)
	require.Equal(t, first, get().PayoutAddress, "an update that leaves the field empty keeps it")
	require.Equal(t, operator, get().Operator, "and keeps the operator")

	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: creator, MinerId: id, PayoutAddress: second})
	require.NoError(t, err)
	require.Equal(t, second, get().PayoutAddress)

	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: creator, MinerId: id, PayoutAddress: strings.ToUpper(first)})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidAddress)
	_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: creator, MinerId: id, Operator: "not-an-address"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidAddress)
	require.Equal(t, second, get().PayoutAddress)
	require.Equal(t, operator, get().Operator, "a refused update changes nothing")
}
