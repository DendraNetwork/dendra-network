package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/cosmos-sdk/types/tx/signing"
	authsign "github.com/cosmos/cosmos-sdk/x/auth/signing"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The fee exemption of a registration at the stake of the welcome (x/jobs/keeper/free_work.go::FreeWork), seen
// from CheckTx and FinalizeBlock. During the welcome the registration stake is 0, so a registration that fails in
// its handler was free: a transaction of eight registrations (the second one fails, "index already set"), or a
// registration past the registration cap, consumed the block quota for nothing, at every block, and kept the
// newcomers it is meant for out of it (adversarial review of 2026-11-26, abuse C1). A registration is exempt
// only alone in its transaction, as the signer's first transaction (sequence 0) and with room in the window.

func welcomeFreeGenesis(t *testing.T, perMiner, perBlock, capPerWindow uint64) ([]byte, *cmttypes.ValidatorSet, []sanctionActor) {
	t.Helper()
	state, valSet, actors, _ := sanctionGenesis(t)
	var genesis map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &genesis))
	codecApp := newGuardApp(t, dbm.NewMemDB())
	var jobs jobstypes.GenesisState
	codecApp.AppCodec().MustUnmarshalJSON(genesis[jobstypes.ModuleName], &jobs)
	p := &jobs.Params
	p.FreeMsgsPerMinerPerBlock, p.FreeMsgsPerBlock, p.FreeTxMaxGas = perMiner, perBlock, freeGas
	p.MinStake = 20_000_000
	g := guardStart.Unix()
	p.OpenPhase = &jobstypes.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0,
		RampStartTime: g + 30*86400, RampEndTime: g + 60*86400, EndTime: g + 60*86400}
	p.RegistrationCap = &jobstypes.RegistrationCapParams{Enabled: true, WindowSeconds: 86400, CapPerWindow: capPerWindow}
	genesis[jobstypes.ModuleName] = codecApp.AppCodec().MustMarshalJSON(&jobs)
	codecApp.Close()
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	return state, valSet, actors
}

func welcomeRegistration(a sanctionActor) sdk.Msg {
	return &jobstypes.MsgCreateMiner{Creator: a.address, Operator: a.address, MinerId: a.id, Stake: 0, EncPubkey: testEncPubkey}
}

func welcomeBalance(t *testing.T, c *guardChain, a sanctionActor) sdk.Coin {
	t.Helper()
	addr, err := sdk.AccAddressFromBech32(a.address)
	require.NoError(t, err)
	return c.app.BankKeeper.GetBalance(c.headCtx(), addr, "udndr")
}

func welcomeFinalize(t *testing.T, c *guardChain, h int64, txs [][]byte) *abci.ResponseFinalizeBlock {
	t.Helper()
	rsp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: h, Time: guardStart.Add(time.Duration(h) * time.Second), Txs: txs,
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	c.commit(t)
	return rsp
}

var insufficientFee = sdkerrors.ErrInsufficientFee.ABCICode()

// Eight registrations in one transaction pay: without a fee CheckTx refuses them, so two such accounts no longer
// fill a block quota of 16, and the honest newcomer's single registration in the same block is exempt.
func TestFreeRegistrationOfSeveralMessagesPays(t *testing.T) {
	state, valSet, actors := welcomeFreeGenesis(t, 8, 16, 50)
	c := freeChainFrom(t, state, valSet)
	zero := sdk.NewCoins()
	for _, a := range []sanctionActor{actors[1], actors[2]} {
		msgs := make([]sdk.Msg, 8)
		for i := range msgs {
			msgs[i] = welcomeRegistration(a)
		}
		rsp := checkTx(t, c, signedTx(t, c, a, a.key, 0, zero, msgs...))
		require.Equal(t, insufficientFee, rsp.Code, "eight registrations in one transaction pay: %s", rsp.Log)
	}
	honest := signedTx(t, c, actors[3], actors[3].key, 0, zero, welcomeRegistration(actors[3]))
	require.Zero(t, checkTx(t, c, honest).Code, "the newcomer's single registration is exempt")
	rsp := welcomeFinalize(t, c, 2, [][]byte{honest})
	require.Zero(t, rsp.TxResults[0].Code, rsp.TxResults[0].Log)
	has, err := c.app.JobsKeeper.Miner.Has(c.headCtx(), actors[3].id)
	require.NoError(t, err)
	require.True(t, has, "the newcomer registered with 0 DNDR and no fee")
}

// Past the registration cap a registration pays: CheckTx refuses it without a fee, so racing for the daily
// window costs the racer, and the account's balance never pays for a refused attempt it did not sign a fee for.
func TestFreeRegistrationPastTheCapPays(t *testing.T) {
	state, valSet, actors := welcomeFreeGenesis(t, 8, 2000, 1)
	c := freeChainFrom(t, state, valSet)
	zero := sdk.NewCoins()
	first := signedTx(t, c, actors[4], actors[4].key, 0, zero, welcomeRegistration(actors[4]))
	require.Zero(t, checkTx(t, c, first).Code)
	rsp := welcomeFinalize(t, c, 2, [][]byte{first})
	require.Zero(t, rsp.TxResults[0].Code, rsp.TxResults[0].Log)

	b := welcomeBalance(t, c, actors[5])
	ck := checkTx(t, c, signedTx(t, c, actors[5], actors[5].key, 0, zero, welcomeRegistration(actors[5])))
	require.Equal(t, insufficientFee, ck.Code, "the window is full: the registration pays: %s", ck.Log)
	require.Equal(t, b, welcomeBalance(t, c, actors[5]))
}

// Only the signer's first transaction registers for free: a registration that failed in its handler (here at the
// cap, with the window full when FinalizeBlock ran but not when CheckTx did) advanced the sequence, and the next
// attempt of the same account pays.
func TestFreeRegistrationIsTheFirstTransactionOnly(t *testing.T) {
	state, valSet, actors := welcomeFreeGenesis(t, 8, 2000, 1)
	c := freeChainFrom(t, state, valSet)
	zero := sdk.NewCoins()
	winner := signedTx(t, c, actors[4], actors[4].key, 0, zero, welcomeRegistration(actors[4]))
	loser := signedTx(t, c, actors[5], actors[5].key, 0, zero, welcomeRegistration(actors[5]))
	require.Zero(t, checkTx(t, c, winner).Code)
	require.Zero(t, checkTx(t, c, loser).Code, "both see a window with room in CheckTx")
	rsp := welcomeFinalize(t, c, 2, [][]byte{winner, loser})
	require.Zero(t, rsp.TxResults[0].Code, rsp.TxResults[0].Log)
	require.NotZero(t, rsp.TxResults[1].Code, "the second registration of the window fails in its handler")

	// A new window opens a day later: the account has room again, but its sequence is 1.
	_, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: 3, Time: guardStart.Add(2 * 86400 * time.Second),
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	c.commit(t)
	fresh := checkTx(t, c, signedTx(t, c, actors[6], actors[6].key, 0, zero, welcomeRegistration(actors[6])))
	require.Zero(t, fresh.Code, "the new window has room for a first transaction: %s", fresh.Log)
	again := checkTx(t, c, signedTx(t, c, actors[5], actors[5].key, 1, zero, welcomeRegistration(actors[5])))
	require.Equal(t, insufficientFee, again.Code, "a second attempt of one account pays: %s", again.Log)
}

// An unordered registration pays: an unordered transaction does not increment the sequence, so a failing one,
// sent again under a new timeout, would stay the signer's first and consume the quota for nothing at every
// block. The ordered registration of the same account, the control, is exempt.
func TestFreeRegistrationUnorderedPays(t *testing.T) {
	state, valSet, actors := welcomeFreeGenesis(t, 8, 2000, 50)
	c := freeChainFrom(t, state, valSet)
	a := actors[2]
	timeout := c.headCtx().BlockTime().Add(5 * time.Minute)
	ck := checkTx(t, c, unorderedTx(t, c, a, timeout, welcomeRegistration(a)))
	require.Equal(t, insufficientFee, ck.Code, "an unordered registration pays: %s", ck.Log)
	ordered := checkTx(t, c, signedTx(t, c, a, a.key, 0, sdk.NewCoins(), welcomeRegistration(a)))
	require.Zero(t, ordered.Code, "the ordered registration of the same account is exempt: %s", ordered.Log)
}

// unorderedTx signs msgs for the account of a as an unordered transaction without fee, timing out at timeout.
func unorderedTx(t *testing.T, c *guardChain, a sanctionActor, timeout time.Time, msgs ...sdk.Msg) []byte {
	t.Helper()
	addr, err := sdk.AccAddressFromBech32(a.address)
	require.NoError(t, err)
	account := c.app.AuthKeeper.GetAccount(c.headCtx(), addr)
	require.NotNil(t, account)
	cfg := c.app.TxConfig()
	mode, err := authsign.APISignModeToInternal(cfg.SignModeHandler().DefaultMode())
	require.NoError(t, err)
	b := cfg.NewTxBuilder()
	require.NoError(t, b.SetMsgs(msgs...))
	b.SetGasLimit(freeGas)
	b.SetUnordered(true)
	b.SetTimeoutTimestamp(timeout)
	pub := a.key.PubKey()
	require.NoError(t, b.SetSignatures(signing.SignatureV2{PubKey: pub, Data: &signing.SingleSignatureData{SignMode: mode}}))
	signBytes, err := authsign.GetSignBytesAdapter(context.Background(), cfg.SignModeHandler(), mode, authsign.SignerData{
		Address: a.address, ChainID: guardChainID, AccountNumber: account.GetAccountNumber(), PubKey: pub,
	}, b.GetTx())
	require.NoError(t, err)
	sig, err := a.key.Sign(signBytes)
	require.NoError(t, err)
	require.NoError(t, b.SetSignatures(signing.SignatureV2{PubKey: pub, Data: &signing.SingleSignatureData{SignMode: mode, Signature: sig}}))
	bz, err := cfg.TxEncoder()(b.GetTx())
	require.NoError(t, err)
	return bz
}
