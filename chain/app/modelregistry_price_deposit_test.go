package app

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	govkeeper "github.com/cosmos/cosmos-sdk/x/gov/keeper"
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	govv1 "github.com/cosmos/cosmos-sdk/x/gov/types/v1"
	"github.com/stretchr/testify/require"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// A MsgSetModelPrice proposal is checked at deposit, on the application's own x/gov: the SDK's
// Keeper.SubmitProposal (x/gov/keeper/proposal.go, v0.54.4) runs the ValidateBasic of each message before it
// stores the proposal. A set of prices no model can carry, such as the one a client that omits field 5 sends
// (G8 review C1) or a price above the total supply (types/model.go::MaxPriceUdndr), is then refused before the vote
// instead of after it. The deposit reads no registry state:
// the model "m" does not exist, and a well-formed set is still deposited; the handler refuses it at execution.
func TestSetModelPriceProposalIsCheckedAtDeposit(t *testing.T) {
	w := newValWorld(t, "proposer")
	gk := w.app.GovKeeper
	addr := w.app.AuthKeeper.AddressCodec()
	gov, err := addr.BytesToString(authtypes.NewModuleAddress(govtypes.ModuleName))
	require.NoError(t, err)
	authority, err := addr.BytesToString(w.app.ModelregistryKeeper.GetAuthority())
	require.NoError(t, err)
	require.Equal(t, gov, authority, "premise: the registry's authority is the governance account")
	stranger, err := addr.BytesToString(w.accts["proposer"])
	require.NoError(t, err)

	const top = ^uint64(0)
	const bound = modelregistrytypes.MaxPriceUdndr
	refusedBySigner := govtypes.ErrInvalidSigner
	for _, tc := range []struct {
		name         string
		authority    string
		id           string
		fee, out, in uint64
		refused      error // nil: deposited
	}{
		{"an old client without input price", gov, "m", 1_000, 2_000_000, 0, govtypes.ErrInvalidProposalMsg},
		{"the decided prices of the smallest model", gov, "m", 1_000, 1_000_000, 250_000, nil},
		{"an input price equal to the output price", gov, "m", 1, 7, 7, nil},
		{"the three at the total supply", gov, "m", bound, bound, bound, nil},
		{"the largest prices", gov, "m", top, top, top, govtypes.ErrInvalidProposalMsg},
		{"an output price one above the total supply", gov, "m", 1_000, bound + 1, 500, govtypes.ErrInvalidProposalMsg},
		{"the three at zero, which no priced model carries", gov, "m", 0, 0, 0, govtypes.ErrInvalidProposalMsg},
		{"an input price above the output price", gov, "m", 1_000, 2_000, 2_001, govtypes.ErrInvalidProposalMsg},
		{"no fee", gov, "m", 0, 2_000, 500, govtypes.ErrInvalidProposalMsg},
		{"no output price", gov, "m", 1_000, 0, 500, govtypes.ErrInvalidProposalMsg},
		{"only a fee", gov, "m", 1_000, 0, 0, govtypes.ErrInvalidProposalMsg},
		{"only an output price", gov, "m", 0, 2_000, 0, govtypes.ErrInvalidProposalMsg},
		{"only an input price", gov, "m", 0, 0, 1, govtypes.ErrInvalidProposalMsg},
		{"an empty id", gov, "", 1_000, 2_000, 500, govtypes.ErrInvalidProposalMsg},
		{"an authority other than the governance account", stranger, "m", 1_000, 2_000, 500, refusedBySigner},
	} {
		cc, _ := w.ctx.CacheContext()
		msg := &modelregistrytypes.MsgSetModelPrice{Authority: tc.authority, Id: tc.id,
			MinJobFeeUdndr: tc.fee, PriceOutPerMtokUdndr: tc.out, PriceInPerMtokUdndr: tc.in}
		prop, err := gk.SubmitProposal(cc, []sdk.Msg{msg}, "", "title", "summary", w.accts["proposer"], false)
		if tc.refused == nil {
			require.NoError(t, err, tc.name)
			require.NotZero(t, prop.Id, tc.name)
			continue
		}
		require.ErrorIs(t, err, tc.refused, tc.name)
	}

	// An empty authority is refused at deposit by the governance signer rule, which reads the address; the
	// message's own check does not read it (the handler's checkAuthority does).
	cc, _ := w.ctx.CacheContext()
	_, err = gk.SubmitProposal(cc, []sdk.Msg{&modelregistrytypes.MsgSetModelPrice{Id: "m",
		MinJobFeeUdndr: 1_000, PriceOutPerMtokUdndr: 2_000, PriceInPerMtokUdndr: 500}}, "", "title", "summary", w.accts["proposer"], false)
	require.Error(t, err, "an empty authority")
	require.NotErrorIs(t, err, govtypes.ErrInvalidProposalMsg, "an empty authority is not the message check's to refuse")
}

// The same refusal through the transaction a proposer sends, MsgSubmitProposal on the gov message server,
// with its deposit: the old client's proposal is refused and takes no deposit, the same proposal with its
// input price is stored.
func TestSetModelPriceProposalTransactionIsCheckedAtDeposit(t *testing.T) {
	w := newValWorld(t, "proposer")
	addr := w.app.AuthKeeper.AddressCodec()
	gov, err := addr.BytesToString(authtypes.NewModuleAddress(govtypes.ModuleName))
	require.NoError(t, err)
	proposer, err := addr.BytesToString(w.accts["proposer"])
	require.NoError(t, err)
	srv := govkeeper.NewMsgServerImpl(w.app.GovKeeper)
	deposit := sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(1)))
	submit := func(in uint64) (*govv1.MsgSubmitProposalResponse, error) {
		msg := &modelregistrytypes.MsgSetModelPrice{Authority: gov, Id: "m",
			MinJobFeeUdndr: 1_000, PriceOutPerMtokUdndr: 2_000_000, PriceInPerMtokUdndr: in}
		sub, err := govv1.NewMsgSubmitProposal([]sdk.Msg{msg}, deposit, proposer, "", "title", "summary", false)
		require.NoError(t, err)
		return srv.SubmitProposal(w.ctx, sub)
	}
	before := w.app.BankKeeper.GetBalance(w.ctx, w.accts["proposer"], "udndr")
	_, err = submit(0)
	require.ErrorIs(t, err, govtypes.ErrInvalidProposalMsg, "the old client's proposal")
	require.Equal(t, before, w.app.BankKeeper.GetBalance(w.ctx, w.accts["proposer"], "udndr"), "a refused proposal takes no deposit")

	res, err := submit(500_000)
	require.NoError(t, err, "the same proposal with its input price")
	_, err = w.app.GovKeeper.Proposals.Get(w.ctx, res.ProposalId)
	require.NoError(t, err, "the proposal is stored")
}
