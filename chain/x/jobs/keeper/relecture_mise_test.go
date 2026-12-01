package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Adversarial review of the stake (s4-mise). Each test states the safe behaviour; a red test is a
// finding.

func queuedOf(t *testing.T, f *fixture, id string) uint64 {
	t.Helper()
	var q uint64
	for _, e := range mustEntries(t, f, id) {
		q += e.Amount
	}
	return q
}

func mustEntries(t *testing.T, f *fixture, id string) []types.UnbondingEntry {
	t.Helper()
	es, err := f.keeper.MinerUnbondingForTest(f.ctx, id)
	require.NoError(t, err)
	return es
}

// R1. DeleteMiner refuses to leave while an obligation is open (a held fee: the job is still in audit,
// whose deferral is unbounded, miner_vitality.go::hasOpenObligation). UnbondStake does not ask: the
// whole stake leaves, is paid after 14 days, and the cheat slash that lands later finds nothing.
func TestRelectureUnbondEscapesAnOpenObligation(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	m, addr := stakeMiner(t, f, 1, 1000)
	job := types.Job{JobId: "j", MinerId: m.MinerId, Fee: 100}
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", job))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 3))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "j", 50))
	obligated, err := f.keeper.HasOpenObligationForTest(f.ctx, m.MinerId)
	require.NoError(t, err)
	require.True(t, obligated)

	_, err = srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: m.Creator, MinerId: m.MinerId})
	require.Error(t, err, "exit is refused while the audit is open")

	before := f.bank.balOf(addr).AmountOf("udndr").Uint64()
	_, unbondErr := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1000})
	matureQueue(t, f)
	paid := f.bank.balOf(addr).AmountOf("udndr").Uint64() - before

	// The audit concludes "cheated" after the delay: slash_leak_bps of what answers for the fault.
	f.ctx = sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(50)
	m, _ = f.keeper.Miner.Get(f.ctx, m.MinerId)
	require.NoError(t, f.keeper.SlashForTest(f.ctx, &m, 8000, &job, 0, false))
	pools, _ := f.keeper.Pools.Get(f.ctx)
	t.Logf("unbond err=%v, paid to creator=%d, treasury after the cheat slash=%d", unbondErr, paid, pools.Treasury)
	require.Equal(t, uint64(800), pools.Treasury, "the stake committed to an open audit escaped the slash")
}

// R1b. The same escape when the unbond comes before the obligation exists: the miner is drawn (job
// frozen), unbonds at once, then commits and is paid with a held fee; the audit runs past the delay.
// A guard in UnbondStake alone does not see it: the entry must not mature while the miner is obligated.
func TestRelectureUnbondBeforeTheObligationAlsoEscapes(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	m, _ := stakeMiner(t, f, 1, 1000)
	job := types.Job{JobId: "j", MinerId: m.MinerId, Fee: 100}
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", job))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 3))
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1000})
	require.NoError(t, err, "no obligation yet: the guard of UnbondStake, if any, lets it through")
	at(f, 6, 1_000_010)
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "j", 50)) // paid, fee held, audit pending
	matureQueue(t, f)
	f.ctx = sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(50)
	m, _ = f.keeper.Miner.Get(f.ctx, m.MinerId)
	require.NoError(t, f.keeper.SlashForTest(f.ctx, &m, 8000, &job, 0, false))
	pools, _ := f.keeper.Pools.Get(f.ctx)
	t.Logf("treasury after the cheat slash=%d", pools.Treasury)
	require.Equal(t, uint64(800), pools.Treasury, "the queued stake matured while the audit it answers for was open")
}

// R2. The two governance slashes pass no fault height, so the queue is out of reach: a miner that sees
// the proposal unbonds everything during the voting period and the slash takes nothing.
func TestRelectureGovernanceSlashMissesTheQueue(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	authority, err := f.addressCodec.BytesToString(f.keeper.GetAuthority())
	require.NoError(t, err)
	at(f, 5, 1_000_000)
	m, _ := stakeMiner(t, f, 1, 1000)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", types.Job{JobId: "j", MinerId: m.MinerId, Fee: 100}))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 3))
	at(f, 10, 1_000_100) // after the job froze: the withdrawal is committed to it
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1000})
	require.NoError(t, err)
	at(f, 11, 1_000_200)
	_, err = srv.ReportDivergence(f.ctx, &types.MsgReportDivergence{Creator: authority, JobId: "j", MinerCommit: "a", CorrectCommit: "b"})
	require.NoError(t, err)
	pools, _ := f.keeper.Pools.Get(f.ctx)
	t.Logf("treasury=%d queue=%d", pools.Treasury, queuedOf(t, f, m.MinerId))
	require.Equal(t, uint64(800), pools.Treasury, "a proven divergence on a frozen job does not reach the queued stake")
}

// R3. Exit and eviction queue without the entry cap (limit 0), but genesis validation refuses more than
// max_unbonding_entries per miner: a legal state cannot be exported and imported again.
func TestRelectureExitPastTheEntryCapBreaksTheExport(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	m, _ := stakeMiner(t, f, 1, 1000)
	p, _ := f.keeper.Params.Get(f.ctx)
	for i := uint64(0); i < p.Stake.MaxUnbondingEntries; i++ {
		_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1})
		require.NoError(t, err)
	}
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs, "control: at the cap the export validates")

	_, err = srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: m.Creator, MinerId: m.MinerId})
	require.NoError(t, err)
	require.Equal(t, int(p.Stake.MaxUnbondingEntries)+1, len(mustEntries(t, f, m.MinerId)))
	gs, err = f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs, "the exported state of a legal exit is refused by genesis validation")
}

// R4. The availability pass skips a miner below the required stake. Before epoch 16 a miner could not
// lower its own stake; now unbonding 1 udndr inside the failure window removes the obligation and the
// slash, and the queued udndr it was meant to reach (availability.go "still answers for it") is moot.
func TestRelectureUnbondOneUnitDodgesTheAvailabilitySlash(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p, _ := f.keeper.Params.Get(f.ctx)
	p.AvailEpochBlocks, p.AvailSlashBps, p.AvailFailK, p.AvailFailWindow, p.AvailSampleBps = 10, 500, 1, 1, 0
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	at(f, 5, 1_000_000)
	a, _ := stakeMiner(t, f, 1, p.MinStake)
	b, _ := stakeMiner(t, f, 40, p.MinStake)
	at(f, 12, 1_000_060) // inside epoch 1 (heights 10..19), the failure window
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: b.Creator, MinerId: b.MinerId, Amount: 1})
	require.NoError(t, err)
	at(f, 20, 1_000_100)
	require.NoError(t, f.keeper.RunAvailabilitySlashForReview(f.ctx, 1, p))
	ga, _ := f.keeper.Miner.Get(f.ctx, a.MinerId)
	gb, _ := f.keeper.Miner.Get(f.ctx, b.MinerId)
	t.Logf("A (kept min_stake) %d -> %d ; B (unbonded 1) %d+%d -> %d+%d", p.MinStake, ga.Stake, p.MinStake-1, 1, gb.Stake, queuedOf(t, f, b.MinerId))
	require.Less(t, ga.Stake, p.MinStake, "control: A, absent, is slashed")
	require.Less(t, gb.Stake+queuedOf(t, f, b.MinerId), p.MinStake, "B, absent too, escaped by unbonding one udndr")
}

// R5. The jury tallies read the live stake. Before epoch 16 it only moved down, by a slash; now two
// jurors seated at 1 DNDR who voted "invalid" add stake after the vote and turn a "valid" tally into a
// "cheated" one.
func TestRelectureTallyWeightMovesAfterTheVote(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	x1, _ := stakeMiner(t, f, 1, 1*dndr)
	x2, _ := stakeMiner(t, f, 40, 1*dndr)
	a, _ := stakeMiner(t, f, 80, 200*dndr)
	require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "j", x1.MinerId+","+x2.MinerId+","+a.MinerId))
	for id, verdict := range map[string]string{x1.MinerId: "0", x2.MinerId: "0", a.MinerId: "1"} {
		require.NoError(t, f.keeper.Commit.Set(f.ctx, "j__verdict__"+id, types.Commit{ResultCommit: verdict}))
	}
	cheated0, valid0 := f.keeper.AuditVerdictTallyForTest(f.ctx, "j", "primary")
	for _, x := range []types.Miner{x1, x2} {
		_, err := srv.AddStake(f.ctx, &types.MsgAddStake{Creator: x.Creator, MinerId: x.MinerId, Amount: 199 * dndr})
		require.NoError(t, err)
	}
	cheated1, valid1 := f.keeper.AuditVerdictTallyForTest(f.ctx, "j", "primary")
	t.Logf("before top-up: cheated=%v valid=%v ; after: cheated=%v valid=%v", cheated0, valid0, cheated1, valid1)
	require.Equal(t, cheated0, cheated1, "the tally moved after the votes were cast")
	require.Equal(t, valid0, valid1)
}

// R7 (expected green). Export then import keeps every queue entry, its amount, recipient and completion
// time, once each, and the sequence restarts above the largest imported one.
func TestRelectureQueueSurvivesExportImport(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 5, 1_000_000)
	a, _ := stakeMiner(t, f, 1, 1000)
	b, _ := stakeMiner(t, f, 40, 1000)
	for _, x := range []types.Miner{a, b, a} {
		_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: x.Creator, MinerId: x.MinerId, Amount: 100})
		require.NoError(t, err)
	}
	_, err := srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: b.Creator, MinerId: b.MinerId})
	require.NoError(t, err)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	require.Len(t, gs.UnbondingQueue, 4)

	g := initFixture(t)
	at(g, 1, 1_000_050)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	again, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	require.Len(t, again.UnbondingQueue, 4)
	for i := range gs.UnbondingQueue {
		x, y := gs.UnbondingQueue[i], again.UnbondingQueue[i]
		require.Equal(t, x.Seq, y.Seq)
		require.Equal(t, x.Amount, y.Amount)
		require.Equal(t, x.Recipient, y.Recipient)
		require.Equal(t, x.CompletionTime, y.CompletionTime)
	}
	require.Equal(t, uint64(100+100), queuedOf(t, g, a.MinerId))
	require.Equal(t, uint64(100+900), queuedOf(t, g, b.MinerId))
	gsrv := keeper.NewMsgServerImpl(g.keeper)
	_, err = gsrv.UnbondStake(g.ctx, &types.MsgUnbondStake{Creator: a.Creator, MinerId: a.MinerId, Amount: 1})
	require.NoError(t, err)
	es := mustEntries(t, g, a.MinerId)
	require.Greater(t, es[len(es)-1].Seq, gs.UnbondingQueue[len(gs.UnbondingQueue)-1].Seq, "no sequence reused")
}

// R6. OpenJob compares the fee to the largest stake present now, without the frozen pool or vitality the
// draw applies: it accepts a job the draw cannot fill. The job is then left unanchored
// (work_committee.go), and its committee is derived live on every read, so it follows the stakes:
// a miner that adds stake walks into it, and leaves it again when it unbonds.
func TestRelectureNashReferenceAndUnanchoredDrift(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p, _ := f.keeper.Params.Get(f.ctx)
	p.VerificationMode, p.AuditSampleBps, p.SlashLeakBps = 1, 1000, 8000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	fee := 200 * dndr
	need := keeper.NashMinStakeForTest(fee, p)
	at(f, 41, 1_000_000)
	m2, _ := stakeMiner(t, f, 1, need/2) // registered at 0: in the frozen pool, does not cover the fee
	w, _ := stakeMiner(t, f, 40, need*40)
	require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, w.MinerId, 41)) // registered after the freeze
	require.NoError(t, f.keeper.Job.Set(f.ctx, "j", types.Job{JobId: "j", Fee: fee}))
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 40))

	// R171: the guard is now a yes or no over each candidate's open jobs (stake.go::nashCovered), no longer a
	// reference stake to compare with need.
	covered := f.keeper.NashCoveredForTest(f.ctx, p, fee)
	drawn, err := f.keeper.DeriveCommitteeForReview(f.ctx, "j", 1)
	require.NoError(t, err)
	t.Logf("need=%d (the guard passes: %v) draw=%v", need, covered, drawn)
	f.keeper.AnchorWorkCommitteeForTest(f.ctx, "j")
	raw, _ := f.keeper.WorkCommitteeRawForTest(f.ctx, "j")
	t.Logf("anchor=%q", raw)

	read0, _ := f.keeper.AssignedCommitteeOrderedForTest(f.ctx, "j", 1)
	_, err = srv.AddStake(f.ctx, &types.MsgAddStake{Creator: m2.Creator, MinerId: m2.MinerId, Amount: need})
	require.NoError(t, err)
	read1, _ := f.keeper.AssignedCommitteeOrderedForTest(f.ctx, "j", 1)
	m2now, _ := f.keeper.Miner.Get(f.ctx, m2.MinerId)
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m2.Creator, MinerId: m2.MinerId, Amount: m2now.Stake})
	require.NoError(t, err)
	read2, _ := f.keeper.AssignedCommitteeOrderedForTest(f.ctx, "j", 1)
	t.Logf("assigned committee: before=%v after add-stake=%v after unbond=%v", read0, read1, read2)

	require.False(t, covered && len(drawn) == 0, "OpenJob's guard passes while the draw holds no miner")
	require.Equal(t, read0, read1, "the committee of an open job moved with a stake")
}
