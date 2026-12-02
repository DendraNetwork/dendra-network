package app

import (
	"os"
	"path/filepath"
	"testing"

	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	sdkruntime "github.com/cosmos/cosmos-sdk/runtime"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/cosmos/cosmos-sdk/x/genutil"
	"github.com/stretchr/testify/require"
)

// s5: with this network's gentx rule, which accepts a MsgDelegate, collect-gentxs of SDK v0.54.4 type-asserts the
// first message to MsgCreateValidator (x/genutil/collect.go, CollectTxs) and panics on the treasury's gentx. With
// the SDK's default rule the same file was a clean refusal. This test asks for a refusal and got a panic.
//
// The command now runs with a rule of its own (cmd/dendrad/cmd/commands.go wires CollectGenTxMessageValidator),
// since genesis validate and InitChain must keep admitting the delegation: the test calls the SDK's collect with
// that rule and asks for the refusal that names the procedure.
func TestReviewS4CollectGentxsPanicsOnTheTreasuryDelegation(t *testing.T) {
	f := newMainnetFixture(t)
	gen, err := f.build(t)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "treasury.json"), f.treasuryDelegation(t), 0o600))
	valCodec := sdkruntime.ValidatorAddressCodec(addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix()))
	require.NotPanics(t, func() {
		_, _, err = genutil.CollectTxs(f.app.AppCodec(), f.app.TxConfig().TxJSONDecoder(), "review", dir, gen,
			banktypes.GenesisBalancesIterator{}, CollectGenTxMessageValidator, valCodec)
	}, "collect-gentxs over the treasury's MsgDelegate")
	t.Logf("collect-gentxs: %v", err)
	require.ErrorContains(t, err, "mainnet-verify", "the refusal names the procedure")
}
