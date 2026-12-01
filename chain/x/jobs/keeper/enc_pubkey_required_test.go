package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// testEncPubkey is a well-formed X25519 public key (32 bytes, hex-encoded) for the fixtures that register
// a miner: CreateMiner refuses a registration that anchors none.
const testEncPubkey = "abababababababab" + "abababababababab" + "abababababababab" + "abababababababab"

// A registration without an encryption key is refused like a malformed one, and before the bond moves.
//
// The anchored key is what makes a key substituted at the relay useless: the client encrypts to the key
// read on chain. A miner registered without one leaves the client nothing to read but the relay's word.
// The handler runs here without the base app's rollback, so a refusal placed after the bond would show as
// coins gone from the account.
func TestCreateMinerRefusesAMissingEncPubkey(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	creator := ssAddr20(t, f, "enc-missing")
	bz, err := f.addressCodec.StringToBytes(creator)
	require.NoError(t, err)
	id := deriveIDFor(t, f, creator)
	f.bank.setBalance(sdk.AccAddress(bz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(5000))))

	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{Creator: creator, MinerId: id, Stake: 1000})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.Contains(t, err.Error(), "enc_pubkey", "refused by the key check, not by another guard")
	has, err := f.keeper.Miner.Has(f.ctx, id)
	require.NoError(t, err)
	require.False(t, has, "nothing registered")
	require.Equal(t, int64(5000), f.bank.balOf(sdk.AccAddress(bz)).AmountOf("udndr").Int64(),
		"the refusal fires before the bond: no coin left the account")
	// A malformed key is refused the same way, the lengths next to 32 bytes included: a rule loosened to a
	// range (at least 16 bytes, at most 32) would let one through.
	for _, tc := range encPubkeyRefused {
		_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{Creator: creator, MinerId: id, Stake: 1000, EncPubkey: tc.key})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "key %s", tc.name)
		require.Contains(t, err.Error(), "enc_pubkey", "key %s: refused by the key check, not by another guard", tc.name)
		has, err := f.keeper.Miner.Has(f.ctx, id)
		require.NoError(t, err)
		require.False(t, has, "key %s: nothing registered", tc.name)
		require.Equal(t, int64(5000), f.bank.balOf(sdk.AccAddress(bz)).AmountOf("udndr").Int64(), "key %s: no coin left the account", tc.name)
	}

	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{Creator: creator, MinerId: id, Stake: 1000, EncPubkey: testEncPubkey})
	require.NoError(t, err, "the same registration with its key goes through")
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, testEncPubkey, m.EncPubkey)
	require.Equal(t, int64(4000), f.bank.balOf(sdk.AccAddress(bz)).AmountOf("udndr").Int64(), "the bond is taken once")
}

// The fee-free registration is granted only when it can succeed: one without a key, or with a malformed
// one, is refused by CreateMiner, so it is not exempt.
func TestFreeWorkCreateMinerNeedsAnEncPubkey(t *testing.T) {
	f, ctx, _, _ := freeFixture(t)
	newOp := ssAddr20(t, f, "free-nokey")
	bz, err := f.addressCodec.StringToBytes(newOp)
	require.NoError(t, err)
	id := deriveIDFor(t, f, newOp)
	f.bank.setBalance(sdk.AccAddress(bz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(5000))))
	create := func(enc string) bool {
		free, err := f.keeper.FreeWork(ctx, []sdk.Msg{&types.MsgCreateMiner{Creator: newOp, Operator: newOp, MinerId: id, Stake: 1000, EncPubkey: enc}}, [][]byte{bz}, true, 500)
		require.NoError(t, err)
		return free
	}
	require.False(t, create(""), "no key: the registration would be refused, so it pays")
	require.False(t, create("abcd"), "a key of the wrong length")
	require.False(t, create(testEncPubkey[:62]+"zz"), "a key that is not hex")
	for _, tc := range encPubkeyRefused {
		require.False(t, create(tc.key), "key %s: the registration would be refused, so it pays", tc.name)
	}
	require.True(t, create(testEncPubkey), "with its key the registration is exempt")
}
