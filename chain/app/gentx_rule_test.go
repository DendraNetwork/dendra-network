package app

import (
	"testing"

	"cosmossdk.io/depinject"
	"cosmossdk.io/log/v2"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/crypto/keys/ed25519"
	"github.com/cosmos/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/genutil"
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"
)

// appConfigBasics are the module basics AppConfig gives the node and the command line (cmd/dendrad/cmd/root.go),
// among them the genutil basic whose gentx rule `dendrad genesis validate`, collect-gentxs and mainnet-verify apply.
func appConfigBasics(t *testing.T) module.BasicManager {
	t.Helper()
	var basics module.BasicManager
	require.NoError(t, depinject.Inject(depinject.Configs(AppConfig(), depinject.Supply(log.NewNopLogger())), &basics))
	return basics
}

func appConfigGenTxRule(t *testing.T) genutiltypes.MessageValidator {
	t.Helper()
	b, ok := appConfigBasics(t)[genutiltypes.ModuleName].(genutil.AppModuleBasic)
	require.True(t, ok, "AppConfig gives no genutil basic of its own")
	require.NotNil(t, b.GenTxValidator)
	return b.GenTxValidator
}

// A gentx holds one message: a MsgCreateValidator, or a MsgDelegate, which the treasury signs offline at the genesis
// ceremony. A transaction that mixes them, holds two of either, holds none or holds anything else is refused.
func TestGenTxRuleTakesOneCreateValidatorOrOneDelegation(t *testing.T) {
	rule := appConfigGenTxRule(t)
	valKey := secp256k1.GenPrivKeyFromSecret([]byte("gentx rule validator"))
	valoper := sdk.ValAddress(valKey.PubKey().Address()).String()
	delegator := sdk.AccAddress(secp256k1.GenPrivKeyFromSecret([]byte("gentx rule treasury")).PubKey().Address()).String()
	create, err := stakingtypes.NewMsgCreateValidator(valoper, ed25519.GenPrivKeyFromSecret([]byte("gentx rule consensus")).PubKey(),
		sdk.NewCoin(MainnetDenom, sdkmath.NewInt(1_000_000)), stakingtypes.NewDescription("test", "", "", "", ""),
		stakingtypes.NewCommissionRates(sdkmath.LegacyNewDecWithPrec(1, 1), sdkmath.LegacyNewDecWithPrec(2, 1), sdkmath.LegacyNewDecWithPrec(1, 2)),
		sdkmath.OneInt())
	require.NoError(t, err)
	delegate := stakingtypes.NewMsgDelegate(delegator, valoper, sdk.NewCoin(MainnetDenom, sdkmath.NewInt(1_000_000)))

	require.NoError(t, rule([]sdk.Msg{create}), "one MsgCreateValidator")
	require.NoError(t, rule([]sdk.Msg{delegate}), "one MsgDelegate")

	cases := []struct {
		name  string
		msgs  []sdk.Msg
		match string
	}{
		{"a MsgCreateValidator and a MsgDelegate in one transaction", []sdk.Msg{create, delegate}, "holds 2 messages"},
		{"a MsgDelegate and a MsgCreateValidator in one transaction", []sdk.Msg{delegate, create}, "holds 2 messages"},
		{"two MsgDelegate", []sdk.Msg{delegate, delegate}, "holds 2 messages"},
		{"no message", []sdk.Msg{}, "holds 0 messages"},
		{"another message", []sdk.Msg{banktypes.NewMsgSend(sdk.AccAddress(make([]byte, 20)), sdk.AccAddress(make([]byte, 20)),
			sdk.NewCoins(sdk.NewInt64Coin(MainnetDenom, 1)))}, "holds a *types.MsgSend"},
		{"a MsgDelegate of nothing", []sdk.Msg{stakingtypes.NewMsgDelegate(delegator, valoper, sdk.NewCoin(MainnetDenom, sdkmath.ZeroInt()))},
			"not a positive amount"},
		{"a MsgDelegate with no amount", []sdk.Msg{&stakingtypes.MsgDelegate{DelegatorAddress: delegator, ValidatorAddress: valoper}},
			"not a positive amount"},
		{"a MsgDelegate from no address", []sdk.Msg{stakingtypes.NewMsgDelegate("", valoper, sdk.NewInt64Coin(MainnetDenom, 1))},
			"delegator"},
		{"a MsgDelegate to an account address", []sdk.Msg{stakingtypes.NewMsgDelegate(delegator, delegator, sdk.NewInt64Coin(MainnetDenom, 1))},
			"validator"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, rule(tc.msgs), tc.match)
		})
	}
}
