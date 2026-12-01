package app

import (
	"testing"

	"cosmossdk.io/depinject"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	dbm "github.com/cosmos/cosmos-db"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingexported "github.com/cosmos/cosmos-sdk/x/auth/vesting/exported"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
)

// clientRegistry is the interface registry the command line builds from AppConfig (cmd/dendrad/cmd/root.go), the
// one that decodes an account for `dendrad query auth account` and writes the mainnet genesis.
func clientRegistry(t *testing.T) codectypes.InterfaceRegistry {
	t.Helper()
	var reg codectypes.InterfaceRegistry
	require.NoError(t, depinject.Inject(depinject.Configs(AppConfig(), depinject.Supply(log.NewNopLogger())), &reg))
	return reg
}

// The vesting pockets of the genesis are periodic vesting accounts, so the node and the client know that type as an
// account, a genesis account and a vesting account. No other vesting account and no vesting message is known: no
// account can be made to vest after the genesis, and x/auth/vesting stays unwired.
func TestOnlyThePeriodicVestingAccountIsKnown(t *testing.T) {
	a := newGuardAppOn(t, dbm.NewMemDB(), mainnetTestChainID, nil)
	base := authtypes.NewBaseAccountWithAddress(sdk.AccAddress(make([]byte, 20)))
	coins := sdk.NewCoins(sdk.NewInt64Coin(MainnetDenom, 10))
	periodic, err := vestingtypes.NewPeriodicVestingAccount(base, coins, 1, vestingtypes.Periods{{Length: 1, Amount: coins}})
	require.NoError(t, err)
	others := []proto.Message{
		&vestingtypes.BaseVestingAccount{BaseAccount: base, OriginalVesting: coins, EndTime: 2},
		vestingtypes.NewContinuousVestingAccountRaw(&vestingtypes.BaseVestingAccount{BaseAccount: base, OriginalVesting: coins, EndTime: 2}, 1),
		vestingtypes.NewDelayedVestingAccountRaw(&vestingtypes.BaseVestingAccount{BaseAccount: base, OriginalVesting: coins, EndTime: 2}),
		&vestingtypes.PermanentLockedAccount{BaseVestingAccount: &vestingtypes.BaseVestingAccount{BaseAccount: base, OriginalVesting: coins}},
	}
	messages := []string{
		sdk.MsgTypeURL(&vestingtypes.MsgCreateVestingAccount{}),
		sdk.MsgTypeURL(&vestingtypes.MsgCreatePermanentLockedAccount{}),
		sdk.MsgTypeURL(&vestingtypes.MsgCreatePeriodicVestingAccount{}),
	}

	// An Any read from bytes, as a node reads a genesis or a query answer: NewAnyWithValue keeps the value it packs,
	// and UnpackAny hands that value back without asking the registry. UnpackAny also caches what it reads, and a
	// later read into another interface the value satisfies skips the registry, so each read below takes a fresh Any.
	anyOf := func(t *testing.T, m proto.Message) *codectypes.Any {
		bz, err := proto.Marshal(m)
		require.NoError(t, err)
		return &codectypes.Any{TypeUrl: "/" + proto.MessageName(m), Value: bz}
	}

	for name, reg := range map[string]codectypes.InterfaceRegistry{"node": a.InterfaceRegistry(), "client": clientRegistry(t)} {
		t.Run(name, func(t *testing.T) {
			var acc sdk.AccountI
			require.NoError(t, reg.UnpackAny(anyOf(t, periodic), &acc), "a periodic vesting account reads as an account")
			var gen authtypes.GenesisAccount
			require.NoError(t, reg.UnpackAny(anyOf(t, periodic), &gen), "a periodic vesting account reads as a genesis account")
			var vacc vestingexported.VestingAccount
			require.NoError(t, reg.UnpackAny(anyOf(t, periodic), &vacc), "a periodic vesting account reads as a vesting account")
			require.Equal(t, coins, vacc.GetOriginalVesting())

			for _, other := range others {
				var acc sdk.AccountI
				require.Error(t, reg.UnpackAny(anyOf(t, other), &acc), "%T is known, and the genesis writes no such account", other)
			}
			for _, url := range messages {
				_, err := reg.Resolve(url)
				require.Error(t, err, "%s resolves, and no message makes an account vest", url)
			}
		})
	}
	for _, url := range messages {
		require.Nil(t, a.MsgServiceRouter().HandlerByTypeURL(url), "%s has a handler", url)
	}

	// The node's decoder refuses a transaction that carries one, before any signature is read.
	b := a.TxConfig().NewTxBuilder()
	require.NoError(t, b.SetMsgs(vestingtypes.NewMsgCreateVestingAccount(sdk.AccAddress(make([]byte, 20)),
		sdk.AccAddress([]byte("vesting_destination_")), sdk.NewCoins(sdk.NewCoin(MainnetDenom, sdkmath.NewInt(1))), 2, false)))
	b.SetGasLimit(200_000)
	bz, err := a.TxConfig().TxEncoder()(b.GetTx())
	require.NoError(t, err)
	_, err = a.TxConfig().TxDecoder()(bz)
	require.ErrorContains(t, err, "unable to resolve type URL /cosmos.vesting.v1beta1.MsgCreateVestingAccount")
}
