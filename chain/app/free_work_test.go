package app

import (
	"encoding/json"
	"math/rand"
	"strings"
	"testing"
	"time"

	"cosmossdk.io/log/v2"
	abci "github.com/cometbft/cometbft/abci/types"
	cmttypes "github.com/cometbft/cometbft/types"
	dbm "github.com/cosmos/cosmos-db"
	"github.com/cosmos/cosmos-sdk/baseapp"
	"github.com/cosmos/cosmos-sdk/client/flags"
	cryptotypes "github.com/cosmos/cosmos-sdk/crypto/types"
	simtestutil "github.com/cosmos/cosmos-sdk/testutil/sims"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The fee-free work messages (R153) on the shipped application: its ante handler, its signature checks,
// and a validator whose minimum gas price is not zero, the only setting where the quota bites before G51
// adds a consensus gas price.

const freeGas = 200_000

// freeChain starts a chain of funded actors whose validator asks 1 udndr per gas unit in CheckTx, with
// the work quota at 1 message per miner and 3 per block.
func freeChain(t *testing.T) (*guardChain, []sanctionActor) {
	t.Helper()
	state, valSet, actors := freeGenesis(t)
	return freeChainFrom(t, state, valSet), actors
}

// freeGenesis builds the genesis of freeChain: its keys are drawn at random, so two chains started from
// the same returned state run on the same accounts.
func freeGenesis(t *testing.T) ([]byte, *cmttypes.ValidatorSet, []sanctionActor) {
	t.Helper()
	state, valSet, actors, _ := sanctionGenesis(t)
	var genesis map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state, &genesis))
	codecApp := newGuardApp(t, dbm.NewMemDB())
	var jobs jobstypes.GenesisState
	codecApp.AppCodec().MustUnmarshalJSON(genesis[jobstypes.ModuleName], &jobs)
	jobs.Params.FreeMsgsPerMinerPerBlock, jobs.Params.FreeMsgsPerBlock, jobs.Params.FreeTxMaxGas = 1, 3, freeGas
	genesis[jobstypes.ModuleName] = codecApp.AppCodec().MustMarshalJSON(&jobs)
	codecApp.Close()
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	return state, valSet, actors
}

// freeChainFrom starts a fresh node on a genesis of freeGenesis.
func freeChainFrom(t *testing.T, state []byte, valSet *cmttypes.ValidatorSet) *guardChain {
	t.Helper()
	app := New(log.NewNopLogger(), dbm.NewMemDB(), true, simtestutil.AppOptionsMap{flags.FlagHome: t.TempDir()},
		baseapp.SetChainID(guardChainID), baseapp.SetMinGasPrices("1udndr"))
	return startGuardChain(t, app, guardChainID, guardStart, state, valSet)
}

// signedTx signs msgs for the account of `owner` with `key` (the owner's key, or another one to forge).
func signedTx(t *testing.T, c *guardChain, owner sanctionActor, key cryptotypes.PrivKey, seq uint64, fee sdk.Coins, msgs ...sdk.Msg) []byte {
	t.Helper()
	addr, err := sdk.AccAddressFromBech32(owner.address)
	require.NoError(t, err)
	account := c.app.AuthKeeper.GetAccount(c.headCtx(), addr)
	require.NotNil(t, account)
	tx, err := simtestutil.GenSignedMockTx(rand.New(rand.NewSource(int64(seq)+1)), c.app.TxConfig(), msgs, fee, freeGas,
		guardChainID, []uint64{account.GetAccountNumber()}, []uint64{seq}, key)
	require.NoError(t, err)
	bz, err := c.app.TxConfig().TxEncoder()(tx)
	require.NoError(t, err)
	return bz
}

func checkTx(t *testing.T, c *guardChain, tx []byte) *abci.ResponseCheckTx {
	t.Helper()
	rsp, err := c.app.CheckTx(&abci.RequestCheckTx{Tx: tx, Type: abci.CheckTxType_New})
	require.NoError(t, err)
	return rsp
}

// testEncPubkey is a well-formed X25519 public key (32 bytes, hex-encoded): CreateMiner refuses a
// registration that anchors none.
var testEncPubkey = strings.Repeat("ab", 32)

func freeRegister(a sanctionActor) sdk.Msg {
	return &jobstypes.MsgCreateMiner{Creator: a.address, Operator: a.address, MinerId: a.id, Stake: 1000, EncPubkey: testEncPubkey}
}

// A miner's work message needs no fee, where any other message pays the validator's price.
func TestFreeWorkTxNeedsNoFee(t *testing.T) {
	c, actors := freeChain(t)
	rsp := checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 0, sdk.NewCoins(), freeRegister(actors[0])))
	require.Zero(t, rsp.Code, "a registration with no fee is admitted: %s", rsp.Log)

	send := &banktypes.MsgSend{FromAddress: actors[1].address, ToAddress: actors[2].address,
		Amount: sdk.NewCoins(sdk.NewInt64Coin("udndr", 1))}
	rsp = checkTx(t, c, signedTx(t, c, actors[1], actors[1].key, 0, sdk.NewCoins(), send))
	require.Equal(t, sdkerrors.ErrInsufficientFee.ABCICode(), rsp.Code, "a transfer is not work: %s", rsp.Log)
}

// Beyond the quota a work message is not refused: it takes the normal path and pays.
func TestFreeWorkOverQuotaPaysNormally(t *testing.T) {
	c, actors := freeChain(t)
	require.Zero(t, checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 0, sdk.NewCoins(), freeRegister(actors[0]))).Code)
	again := checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 1, sdk.NewCoins(), freeRegister(actors[0])))
	require.Equal(t, sdkerrors.ErrInsufficientFee.ABCICode(), again.Code, "the second message of the miner is over its quota of 1")
	paid := checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 1, sdk.NewCoins(sdk.NewInt64Coin("udndr", freeGas)), freeRegister(actors[0])))
	require.Zero(t, paid.Code, "paying the validator's price it is admitted: %s", paid.Log)
}

// A forged signature fails in the ante after the fee checker: the quota it would have used is untouched.
func TestFreeWorkForgedSignatureConsumesNothing(t *testing.T) {
	c, actors := freeChain(t)
	forged := checkTx(t, c, signedTx(t, c, actors[1], actors[2].key, 0, sdk.NewCoins(), freeRegister(actors[1])))
	require.NotZero(t, forged.Code, "signed with another key")
	genuine := checkTx(t, c, signedTx(t, c, actors[1], actors[1].key, 0, sdk.NewCoins(), freeRegister(actors[1])))
	require.Zero(t, genuine.Code, "the miner's quota of 1 is still whole: %s", genuine.Log)
}

// The block quota caps the exemption whatever the number of identities, and starts again at the next
// height.
func TestFreeWorkBlockQuotaAndNextHeight(t *testing.T) {
	c, actors := freeChain(t)
	for i := 0; i < 3; i++ {
		rsp := checkTx(t, c, signedTx(t, c, actors[i], actors[i].key, 0, sdk.NewCoins(), freeRegister(actors[i])))
		require.Zero(t, rsp.Code, "actor %d: %s", i, rsp.Log)
	}
	fourth := checkTx(t, c, signedTx(t, c, actors[3], actors[3].key, 0, sdk.NewCoins(), freeRegister(actors[3])))
	require.Equal(t, sdkerrors.ErrInsufficientFee.ABCICode(), fourth.Code, "the block quota of 3 is reached")

	_, err := c.block(2, guardStart.Add(time.Second))
	require.NoError(t, err)
	c.commit(t)
	again := checkTx(t, c, signedTx(t, c, actors[3], actors[3].key, 0, sdk.NewCoins(), freeRegister(actors[3])))
	require.Zero(t, again.Code, "a new height, a new quota: %s", again.Log)
}

// Executed in a block, the exempt registration takes no fee and records the miner.
func TestFreeWorkDeliveredWithoutFee(t *testing.T) {
	c, actors := freeChain(t)
	addr, err := sdk.AccAddressFromBech32(actors[0].address)
	require.NoError(t, err)
	before := c.app.BankKeeper.GetBalance(c.headCtx(), addr, "udndr")
	rsp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: 2, Time: guardStart.Add(time.Second), Txs: [][]byte{signedTx(t, c, actors[0], actors[0].key, 0, sdk.NewCoins(), freeRegister(actors[0]))},
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	require.Len(t, rsp.TxResults, 1)
	require.Zero(t, rsp.TxResults[0].Code, rsp.TxResults[0].Log)
	c.commit(t)
	after := c.app.BankKeeper.GetBalance(c.headCtx(), addr, "udndr")
	require.Equal(t, before.Amount.SubRaw(1000), after.Amount, "only the bond left the account, no fee")
	has, err := c.app.JobsKeeper.Miner.Has(c.headCtx(), actors[0].id)
	require.NoError(t, err)
	require.True(t, has)
}

// After Commit the base app resets the CheckTx state on the header of the block just committed
// (baseapp/abci.go, Commit), while the transaction it admits lands in the next block at the earliest. A
// miner whose work message was executed in that block keeps its quota for the next one: its following
// message, sent once the first is included, is admitted with no fee.
func TestFreeWorkCheckTxCountsTheNextBlock(t *testing.T) {
	c, actors := freeChain(t)
	rsp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: 2, Time: guardStart.Add(time.Second), Txs: [][]byte{signedTx(t, c, actors[0], actors[0].key, 0, sdk.NewCoins(), freeRegister(actors[0]))},
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	require.Zero(t, rsp.TxResults[0].Code, rsp.TxResults[0].Log)
	c.commit(t)

	declare := &jobstypes.MsgDeclareJudge{Creator: actors[0].address, MinerId: actors[0].id, Judge: true}
	next := checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 1, sdk.NewCoins(), declare))
	require.Zero(t, next.Code, "the quota used in block 2 does not count for block 3: %s", next.Log)
	again := checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 2, sdk.NewCoins(), declare))
	require.Equal(t, sdkerrors.ErrInsufficientFee.ABCICode(), again.Code, "a second message for block 3 is over the quota of 1")
}

// A sealed jury votes by a seal then a reveal, the path the mainnet genesis takes for every verdict
// (genesis_mainnet_judges.go seals the juries). Both are work of the seated miner (R153 over R116): its
// operator sends them with no fee, within the quota; anyone else pays.
func TestFreeWorkSealAndRevealNeedNoFee(t *testing.T) {
	c, actors := freeChain(t)
	rsp, err := c.app.FinalizeBlock(&abci.RequestFinalizeBlock{
		Height: 2, Time: guardStart.Add(time.Second), Txs: [][]byte{signedTx(t, c, actors[0], actors[0].key, 0, sdk.NewCoins(), freeRegister(actors[0]))},
		NextValidatorsHash: c.valSet.Hash(), ProposerAddress: c.valSet.Proposer.Address,
	})
	require.NoError(t, err)
	require.Zero(t, rsp.TxResults[0].Code, rsp.TxResults[0].Log)
	c.commit(t)

	seal := func(creator string) sdk.Msg {
		return &jobstypes.MsgSealVerdict{Creator: creator, JobId: "j", MinerId: actors[0].id, Jury: jobstypes.JuryKind_JURY_KIND_AUDIT,
			Round: 1, Seal: strings.Repeat("cd", 32)}
	}
	reveal := &jobstypes.MsgRevealVerdict{Creator: actors[0].address, JobId: "j", MinerId: actors[0].id, Jury: jobstypes.JuryKind_JURY_KIND_AUDIT,
		Round: 1, Vote: jobstypes.VerdictVote_VERDICT_VOTE_VALID, Salt: strings.Repeat("ef", 32)}

	stranger := checkTx(t, c, signedTx(t, c, actors[1], actors[1].key, 0, sdk.NewCoins(), seal(actors[1].address)))
	require.Equal(t, sdkerrors.ErrInsufficientFee.ABCICode(), stranger.Code, "a seal for a miner its signer does not operate pays")
	sealed := checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 1, sdk.NewCoins(), seal(actors[0].address)))
	require.Zero(t, sealed.Code, "the operator's seal needs no fee: %s", sealed.Log)
	over := checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 2, sdk.NewCoins(), reveal))
	require.Equal(t, sdkerrors.ErrInsufficientFee.ABCICode(), over.Code, "the reveal is a second message for block 3, over the quota of 1")

	_, err = c.block(3, guardStart.Add(2*time.Second))
	require.NoError(t, err)
	c.commit(t)
	revealed := checkTx(t, c, signedTx(t, c, actors[0], actors[0].key, 1, sdk.NewCoins(), reveal))
	require.Zero(t, revealed.Code, "in the next block the operator's reveal needs no fee: %s", revealed.Log)
}
