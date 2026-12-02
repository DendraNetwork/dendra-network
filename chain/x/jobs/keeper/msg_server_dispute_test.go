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

// Dispute primitive: on a settled job with dispute_window>0, the disputer escrows the bond and the state
// becomes "...+disputed"; feature off, unsettled job, or a second dispute are refused.
func TestDisputeVerdict(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)

	disp, err := f.addressCodec.BytesToString(sdk.AccAddress([]byte("disputer_addr_0001__")))
	require.NoError(t, err)

	// settled job
	require.NoError(t, gvSetJob(f, f.ctx, "j1", types.Job{JobId: "j1", State: "settled", Fee: 5000}))

	// (a) feature off (dispute_window=0, the default): refused
	_, err = srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "j1"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)

	// Enable disputes and the bond.
	p := keeper.RedundantTestParams()
	p.DisputeWindow = 10
	p.DisputeBond = 1000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))

	// (b) unsettled job: refused
	require.NoError(t, gvSetJob(f, f.ctx, "jopen", types.Job{JobId: "jopen", State: "open"}))
	_, err = srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "jopen"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)

	// (c) valid dispute: OK, bond escrowed on the module, state "disputed"
	_, err = srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "j1"})
	require.NoError(t, err)
	got, err := f.keeper.Job.Get(f.ctx, "j1")
	require.NoError(t, err)
	require.Contains(t, got.State, "disputed")
	require.Equal(t, disp, got.Disputer)
	require.Equal(t, uint64(1000), got.DisputeBond)
	require.Equal(t, "1000", f.bank.mod[types.ModuleName].AmountOf("udndr").String())

	// (d) second dispute: refused (anti-replay)
	_, err = srv.DisputeVerdict(f.ctx, &types.MsgDisputeVerdict{Creator: disp, JobId: "j1"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
}

// ResolveDispute (authority path): upheld means refund and reward; rejected sends the bond to the
// Treasury; non-authority, undisputed job, or a second resolution are refused.
func TestResolveDispute(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)

	dispBytes := sdk.AccAddress([]byte("disputer_addr_0002__"))
	disp, err := f.addressCodec.BytesToString(dispBytes)
	require.NoError(t, err)

	// Disputed job (bond=1000), Treasury at 5000, module funded (simulates real stakes and escrows).
	require.NoError(t, gvSetJob(f, f.ctx, "j1", types.Job{JobId: "j1", State: "settled+disputed", Disputer: disp, DisputeBond: 1000}))
	require.NoError(t, f.keeper.Pools.Set(f.ctx, types.Pools{Treasury: 5000}))
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10000)))

	// non-authority: refused
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: disp, JobId: "j1", Upheld: true})
	require.ErrorIs(t, err, types.ErrInvalidSigner)

	// authority + upheld: the disputer receives bond+reward (1000+1000); Treasury 5000 -> 4000; state "resolved"
	balBefore := f.bank.balOf(dispBytes).AmountOf("udndr")
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "j1", Upheld: true})
	require.NoError(t, err)
	got, _ := f.keeper.Job.Get(f.ctx, "j1")
	require.Contains(t, got.State, "resolved")
	pools, _ := f.keeper.Pools.Get(f.ctx)
	require.Equal(t, uint64(4000), pools.Treasury)
	balAfter := f.bank.balOf(dispBytes).AmountOf("udndr")
	require.Equal(t, "2000", balAfter.Sub(balBefore).String())

	// second resolution: refused (anti-replay)
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "j1", Upheld: true})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)

	// undisputed job: refused
	require.NoError(t, gvSetJob(f, f.ctx, "j2", types.Job{JobId: "j2", State: "settled"}))
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "j2", Upheld: false})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)

	// rejected (upheld=false): bond to the Treasury
	require.NoError(t, gvSetJob(f, f.ctx, "j3", types.Job{JobId: "j3", State: "settled+disputed", Disputer: disp, DisputeBond: 700}))
	require.NoError(t, f.keeper.Pools.Set(f.ctx, types.Pools{Treasury: 100}))
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "j3", Upheld: false})
	require.NoError(t, err)
	pools, _ = f.keeper.Pools.Get(f.ctx)
	require.Equal(t, uint64(800), pools.Treasury)
}

// Restitution: a dispute judged valid (upheld) reverses the slash recorded at settlement (it credits
// back the wronged miner's stake) in addition to refunding and rewarding the disputer.
func TestResolveDisputeReversesSlash(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)

	dispBytes := sdk.AccAddress([]byte("disputer_addr_0003__"))
	disp, err := f.addressCodec.BytesToString(dispBytes)
	require.NoError(t, err)

	// Miner slashed at settlement: post-slash stake = 500 (it lost 300).
	require.NoError(t, gvSetMiner(f, f.ctx, "m1", types.Miner{MinerId: "m1", Stake: 500}))
	// Disputed job carrying the proof of the slash (m1 -300) and a bond of 1000.
	require.NoError(t, gvSetJob(f, f.ctx, "jd", types.Job{
		JobId: "jd", State: "settled+disputed", Disputer: disp, DisputeBond: 1000,
		SlashRecords: []types.SlashRecord{{MinerId: "m1", Amount: 300}},
	}))
	require.NoError(t, f.keeper.Pools.Set(f.ctx, types.Pools{Treasury: 5000}))
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(10000)))

	balBefore := f.bank.balOf(dispBytes).AmountOf("udndr")
	_, err = srv.ResolveDispute(f.ctx, &types.MsgResolveDispute{Authority: f.authority, JobId: "jd", Upheld: true})
	require.NoError(t, err)

	// Stake restored: 500 + 300 = 800.
	m, _ := f.keeper.Miner.Get(f.ctx, "m1")
	require.Equal(t, uint64(800), m.Stake)
	// Treasury: 5000 - 300 (restitution) - 1000 (reward) = 3700.
	pools, _ := f.keeper.Pools.Get(f.ctx)
	require.Equal(t, uint64(3700), pools.Treasury)
	// Disputer: bond + reward = 1000 + 1000 = 2000.
	balAfter := f.bank.balOf(dispBytes).AmountOf("udndr")
	require.Equal(t, "2000", balAfter.Sub(balBefore).String())
}

// Permissionless AdjudicateDispute: a fresh committee (votes under `<job>__redo__verdict__<m>` since G154,
// stake-weighted, outside the original committee) decides without governance on an optimistic primary. The
// original committee is made deterministic through stake (3 large, 4 small: the participation floor). The
// restitution of a redundant committee's slash it once decided compared embeddings and is retired
// (g154_sealed_embedding_test.go::TestG154OpenRedoJuryVotesByItsVerdicts).
func TestAdjudicateDispute(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)

	dispBytes := sdk.AccAddress([]byte("disputer_addr_0004__"))
	disp, err := f.addressCodec.BytesToString(dispBytes)
	require.NoError(t, err)

	// 7 miners: 3 with a large stake form the deterministic original committee (score = hash/stake, so a large
	// stake takes precedence); 4 with a small stake are the fresh jurors (so outside the original committee).
	const bigStake = uint64(1_000_000_000_000)
	for _, id := range []string{"mA", "mB", "mC"} {
		require.NoError(t, gvSetMiner(f, f.ctx, id, types.Miner{MinerId: id, Stake: bigStake}))
	}
	fresh := []string{"mD", "mE", "mF", "mG"}
	for _, id := range fresh {
		require.NoError(t, gvSetMiner(f, f.ctx, id, types.Miner{MinerId: id, Stake: 1}))
	}

	p := keeper.RedundantTestParams()
	p.DisputeWindow = 10
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	f.ctx = sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(20) // past the window
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(100000)))

	// (a) window not elapsed (DisputeHeight=100, 20 < 110): refused
	require.NoError(t, gvSetJob(f, f.ctx, "jw", types.Job{JobId: "jw", State: "settled+disputed", DisputeHeight: 100}))
	_, err = srv.AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disp, JobId: "jw"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "window has not elapsed")

	// (b) Upheld: the optimistic primary mC answered falsely; the fresh committee (mD..mG) votes it invalid, so the
	// hard slash lands and the disputer gets its bond back and a reward.
	require.NoError(t, f.keeper.Commit.Set(f.ctx, "ju__mC", types.Commit{ResultCommit: testEmbeddingHash}))
	redoVotes(f, t, "ju", types.RedoVerdictInvalid, fresh...)
	redoAnchor(f, t, "ju", fresh...) // fresh committee drawn and anchored
	require.NoError(t, gvSetJob(f, f.ctx, "ju", types.Job{
		JobId: "ju", State: "open+paid+optimistic+disputed", MinerId: "mC",
		Disputer: disp, DisputeBond: 1000, DisputeHeight: 1,
	}))
	require.NoError(t, f.keeper.Pools.Set(f.ctx, types.Pools{Treasury: 5000}))

	balBefore := f.bank.balOf(dispBytes).AmountOf("udndr")
	_, err = srv.AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disp, JobId: "ju"})
	require.NoError(t, err)
	gotJob, _ := f.keeper.Job.Get(f.ctx, "ju")
	require.Contains(t, gotJob.State, "+resolved+adjudicated")
	slash := bigStake * p.SlashLeakBps / 10000
	mC, _ := f.keeper.Miner.Get(f.ctx, "mC")
	require.Equal(t, bigStake-slash, mC.Stake) // hard slash
	poolsU, _ := f.keeper.Pools.Get(f.ctx)
	require.Equal(t, 5000+slash-1000, poolsU.Treasury) // + the slash (no fee owed to a client) - 1000 (reward)
	balAfter := f.bank.balOf(dispBytes).AmountOf("udndr")
	require.Equal(t, "2000", balAfter.Sub(balBefore).String()) // bond+reward

	// (c) anti-replay: refused
	_, err = srv.AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disp, JobId: "ju"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.ErrorContains(t, err, "already resolved")

	// (d) Rejected: the fresh committee votes mC's answer on another job valid, so mC is vindicated and the bond
	// goes to the Treasury.
	mCBefore, _ := f.keeper.Miner.Get(f.ctx, "mC")
	require.NoError(t, f.keeper.Commit.Set(f.ctx, "jr__mC", types.Commit{ResultCommit: testEmbeddingHash}))
	redoVotes(f, t, "jr", types.RedoVerdictValid, fresh...)
	redoAnchor(f, t, "jr", fresh...)
	require.NoError(t, gvSetJob(f, f.ctx, "jr", types.Job{
		JobId: "jr", State: "open+paid+optimistic+disputed", MinerId: "mC",
		Disputer: disp, DisputeBond: 700, DisputeHeight: 1,
	}))
	require.NoError(t, f.keeper.Pools.Set(f.ctx, types.Pools{Treasury: 100}))
	_, err = srv.AdjudicateDispute(f.ctx, &types.MsgAdjudicateDispute{Creator: disp, JobId: "jr"})
	require.NoError(t, err)
	poolsR, _ := f.keeper.Pools.Get(f.ctx)
	require.Equal(t, uint64(800), poolsR.Treasury) // 100 + 700 (confiscated bond), no slash
	mCAfter, _ := f.keeper.Miner.Get(f.ctx, "mC")
	require.Equal(t, mCBefore.Stake, mCAfter.Stake, "vindicated: the stake is untouched")
}
