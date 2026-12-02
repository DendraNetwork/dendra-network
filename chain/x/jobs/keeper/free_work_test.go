package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// freeFixture: one miner `mF` operated by `op`, quotas of 2 per miner and 3 per block, gas cap 1000.
func freeFixture(t *testing.T) (*fixture, sdk.Context, string, []byte) {
	t.Helper()
	f := initFixture(t)
	p := keeper.RedundantTestParams()
	p.FreeMsgsPerMinerPerBlock, p.FreeMsgsPerBlock, p.FreeTxMaxGas = 2, 3, 1000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	op := ssAddr20(t, f, "free-op")
	opBz, err := f.addressCodec.StringToBytes(op)
	require.NoError(t, err)
	require.NoError(t, gvSetMiner(f, f.ctx, "mF", types.Miner{MinerId: "mF", Operator: op, Creator: op, Stake: 1000}))
	return f, sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(10), op, opBz
}

func commitOf(op, miner string) sdk.Msg {
	return &types.MsgCreateCommit{Creator: op, JobId: "job__" + miner, ResultCommit: embeddingHashOf("r"), AnswerHash: testAnswerHash}
}

func sealOf(creator, miner string) sdk.Msg {
	return &types.MsgSealVerdict{Creator: creator, JobId: "job", MinerId: miner, Jury: types.JuryKind_JURY_KIND_AUDIT, Round: 1,
		Seal: "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"}
}

func revealOf(creator, miner string) sdk.Msg {
	return &types.MsgRevealVerdict{Creator: creator, JobId: "job", MinerId: miner, Jury: types.JuryKind_JURY_KIND_AUDIT, Round: 1,
		Vote: types.VerdictVote_VERDICT_VOTE_VALID, Salt: "efefefefefefefefefefefefefefefefefefefefefefefefefefefefefefefef"}
}

// Each work message type is exempt, alone or together; any other type, or a mix, pays.
func TestFreeWorkOnlyListedTypes(t *testing.T) {
	cases := map[string]struct {
		msgs   func(op string) []sdk.Msg
		exempt bool
	}{
		"commit": {func(op string) []sdk.Msg { return []sdk.Msg{commitOf(op, "mF")} }, true},
		"verdict": {func(op string) []sdk.Msg {
			return []sdk.Msg{&types.MsgCreateCommit{Creator: op, JobId: "job__verdict__mF"}}
		}, true},
		"epoch marker": {func(op string) []sdk.Msg {
			return []sdk.Msg{&types.MsgCreateCommit{Creator: op, JobId: "e4__reveals__mF"}}
		}, true},
		"presence":      {func(op string) []sdk.Msg { return []sdk.Msg{&types.MsgProveAvailability{Creator: op, MinerId: "mF"}} }, true},
		"served models": {func(op string) []sdk.Msg { return []sdk.Msg{&types.MsgSetServedModels{Creator: op, MinerId: "mF"}} }, true},
		"judge": {func(op string) []sdk.Msg {
			return []sdk.Msg{&types.MsgDeclareJudge{Creator: op, MinerId: "mF", Judge: true}}
		}, true},
		"seal verdict":   {func(op string) []sdk.Msg { return []sdk.Msg{sealOf(op, "mF")} }, true},
		"reveal verdict": {func(op string) []sdk.Msg { return []sdk.Msg{revealOf(op, "mF")} }, true},
		"two work msgs": {func(op string) []sdk.Msg {
			return []sdk.Msg{commitOf(op, "mF"), &types.MsgProveAvailability{Creator: op, MinerId: "mF"}}
		}, true},
		"open job":     {func(op string) []sdk.Msg { return []sdk.Msg{&types.MsgOpenJob{Creator: op, JobId: "j", Fee: 1}} }, false},
		"update miner": {func(op string) []sdk.Msg { return []sdk.Msg{&types.MsgUpdateMiner{Creator: op, MinerId: "mF"}} }, false},
		"bank send":    {func(op string) []sdk.Msg { return []sdk.Msg{&banktypes.MsgSend{FromAddress: op, ToAddress: op}} }, false},
		"work and a send": {func(op string) []sdk.Msg {
			return []sdk.Msg{commitOf(op, "mF"), &banktypes.MsgSend{FromAddress: op, ToAddress: op}}
		}, false},
		"bad commit key": {func(op string) []sdk.Msg { return []sdk.Msg{&types.MsgCreateCommit{Creator: op, JobId: "nokey"}} }, false},
		"unknown miner":  {func(op string) []sdk.Msg { return []sdk.Msg{commitOf(op, "mGhost")} }, false},
		"no message":     {func(op string) []sdk.Msg { return nil }, false},
		"creator mismatch": {func(op string) []sdk.Msg {
			return []sdk.Msg{&types.MsgProveAvailability{Creator: "dendra1other", MinerId: "mF"}}
		}, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, ctx, op, opBz := freeFixture(t)
			free, err := f.keeper.FreeWork(ctx, c.msgs(op), [][]byte{opBz}, true, 500)
			require.NoError(t, err)
			require.Equal(t, c.exempt, free)
		})
	}
}

// Only the operator of the miner a message names is exempt, alone, under the gas cap, with the exemption on.
func TestFreeWorkSignerAndGas(t *testing.T) {
	f, ctx, op, opBz := freeFixture(t)
	other := ssAddr20(t, f, "free-other")
	otherBz, err := f.addressCodec.StringToBytes(other)
	require.NoError(t, err)
	free, err := f.keeper.FreeWork(ctx, []sdk.Msg{commitOf(other, "mF")}, [][]byte{otherBz}, true, 500)
	require.NoError(t, err)
	require.False(t, free, "a signer that does not operate the miner pays")
	free, err = f.keeper.FreeWork(ctx, []sdk.Msg{commitOf(op, "mF")}, [][]byte{opBz, otherBz}, true, 500)
	require.NoError(t, err)
	require.False(t, free, "two signers pay")
	free, err = f.keeper.FreeWork(ctx, []sdk.Msg{commitOf(op, "mF")}, [][]byte{opBz}, true, 1001)
	require.NoError(t, err)
	require.False(t, free, "a gas limit above free_tx_max_gas pays")
	for _, off := range []func(*types.Params){
		func(p *types.Params) { p.FreeMsgsPerMinerPerBlock = 0 },
		func(p *types.Params) { p.FreeMsgsPerBlock = 0 },
		func(p *types.Params) { p.FreeTxMaxGas = 0 },
	} {
		p, err := f.keeper.Params.Get(ctx)
		require.NoError(t, err)
		off(&p)
		require.NoError(t, f.keeper.Params.Set(ctx, p))
		free, err = f.keeper.FreeWork(ctx, []sdk.Msg{commitOf(op, "mF")}, [][]byte{opBz}, true, 500)
		require.NoError(t, err)
		require.False(t, free, "a parameter at 0 turns the exemption off")
		p.FreeMsgsPerMinerPerBlock, p.FreeMsgsPerBlock, p.FreeTxMaxGas = 2, 3, 1000
		require.NoError(t, f.keeper.Params.Set(ctx, p))
	}
}

// The quotas count messages per miner and per block at one height, and start again at the next height.
func TestFreeWorkQuotaPerMinerAndBlock(t *testing.T) {
	f, ctx, op, opBz := freeFixture(t)
	op2 := ssAddr20(t, f, "free-op-2")
	op2Bz, err := f.addressCodec.StringToBytes(op2)
	require.NoError(t, err)
	require.NoError(t, gvSetMiner(f, f.ctx, "mG", types.Miner{MinerId: "mG", Operator: op2, Creator: op2, Stake: 1000}))
	one := func(ctx sdk.Context, signer string, bz []byte, miner string) bool {
		free, err := f.keeper.FreeWork(ctx, []sdk.Msg{commitOf(signer, miner)}, [][]byte{bz}, true, 500)
		require.NoError(t, err)
		return free
	}
	require.True(t, one(ctx, op, opBz, "mF"))
	require.True(t, one(ctx, op, opBz, "mF"))
	require.False(t, one(ctx, op, opBz, "mF"), "a third message of mF in the block is over its quota")
	require.True(t, one(ctx, op2, op2Bz, "mG"))
	require.False(t, one(ctx, op2, op2Bz, "mG"), "the block quota of 3 is reached")
	// A transaction of two messages counts two.
	next := ctx.WithBlockHeight(11)
	free, err := f.keeper.FreeWork(next, []sdk.Msg{commitOf(op, "mF"), commitOf(op, "mF"), commitOf(op, "mF")}, [][]byte{opBz}, true, 500)
	require.NoError(t, err)
	require.False(t, free, "three messages of mF exceed its quota of 2 even in a fresh block")
	require.True(t, one(next, op, opBz, "mF"), "the counts start again at the next height")
	used, err := f.keeper.FreeUse.Get(next, "mF")
	require.NoError(t, err)
	require.Equal(t, types.FreeUse{Height: 11, Count: 1}, used, "the over-quota transaction consumed nothing")
}

// A registration is exempt only when it can succeed: derived id, stake at the minimum, funds on hand.
func TestFreeWorkCreateMinerNeedsFunds(t *testing.T) {
	f, ctx, _, _ := freeFixture(t)
	newOp := ssAddr20(t, f, "free-newcomer")
	bz, err := f.addressCodec.StringToBytes(newOp)
	require.NoError(t, err)
	id := deriveIDFor(t, f, newOp)
	create := func(minerId string, stake uint64) bool {
		free, err := f.keeper.FreeWork(ctx, []sdk.Msg{&types.MsgCreateMiner{Creator: newOp, Operator: newOp, MinerId: minerId, Stake: stake, EncPubkey: testEncPubkey}}, [][]byte{bz}, true, 500)
		require.NoError(t, err)
		return free
	}
	f.bank.setBalance(sdk.AccAddress(bz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(999))))
	require.False(t, create(id, 1000), "a stake the creator cannot pay")
	f.bank.setBalance(sdk.AccAddress(bz), sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(5000))))
	require.False(t, create(id, 999), "a stake below min_stake")
	require.False(t, create("dmnr1chosen", 1000), "a chosen id")
	require.True(t, create(id, 1000))
}

// A sealed jury's verdict travels as a seal then a reveal (R153 over R116): fee-free for the miner's
// operator, within the same per-miner quota as its other work; a signer that does not operate the miner
// pays, whatever the message says.
func TestFreeWorkSealAndRevealOperatorAndQuota(t *testing.T) {
	f, ctx, op, opBz := freeFixture(t)
	other := ssAddr20(t, f, "free-seal-other")
	otherBz, err := f.addressCodec.StringToBytes(other)
	require.NoError(t, err)
	free := func(ctx sdk.Context, bz []byte, msgs ...sdk.Msg) bool {
		ok, err := f.keeper.FreeWork(ctx, msgs, [][]byte{bz}, true, 500)
		require.NoError(t, err)
		return ok
	}
	require.False(t, free(ctx, otherBz, sealOf(other, "mF")), "a seal for a miner the signer does not operate pays")
	require.False(t, free(ctx, otherBz, revealOf(other, "mF")), "a reveal for a miner the signer does not operate pays")
	require.False(t, free(ctx, otherBz, sealOf(op, "mF")), "a creator that is not the signer pays")
	require.False(t, free(ctx, opBz, revealOf(op, "mGhost")), "an unknown miner pays")

	require.True(t, free(ctx, opBz, sealOf(op, "mF")), "the operator's seal is exempt")
	require.True(t, free(ctx, opBz, revealOf(op, "mF")), "the operator's reveal is exempt")
	require.False(t, free(ctx, opBz, revealOf(op, "mF")), "a third message of mF in the block is over its quota of 2")
	used, err := f.keeper.FreeUse.Get(ctx, "mF")
	require.NoError(t, err)
	require.Equal(t, types.FreeUse{Height: 10, Count: 2}, used, "the seal and the reveal each counted one, the refused ones nothing")

	next := ctx.WithBlockHeight(11)
	require.False(t, free(next, opBz, commitOf(op, "mF"), sealOf(op, "mF"), revealOf(op, "mF")),
		"three work messages in one transaction exceed the quota of 2 even in a fresh block")
	require.True(t, free(next, opBz, sealOf(op, "mF"), revealOf(op, "mF")), "two fit")
}
