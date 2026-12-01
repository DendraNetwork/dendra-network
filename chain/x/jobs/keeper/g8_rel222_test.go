package keeper_test

import (
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, after the money review of R222 and R233. Two ways out of a rejudge (R233) released the held pay of a primary
// whose judge is revoked without an audit, while a judge in force could judge it:
//   - C2: a human dispute that reached its deadline before the lottery had run was counted as summoning no jury, and
//     closed as never audited; `resolveDisputedAudit` counts that pending lottery as a summons.
//   - C1: a rejudge that waits for a decentralised seed and reaches the stranded-retention bound closed as never
//     audited, so a proposer that withheld the seed at that block paid the primary; the trade is now undone at the
//     bound, as the lottery undoes it: the client refunded, the primary neither paid nor slashed. The lottery's own
//     bound, during a seed outage, does the same for a job of a revoked judge while a judge in force can seat a
//     jury at the floor; below the floor both close as never audited, with a seed or without.
// The worlds are those of g8_s12_rejudge_test.go: rjFloorWorld (the lottery's job jFloor, 80 000 held, a judge in
// force with five servers) and rjWorld (a sealed jury of the revoked judge that convicts, 70 000 held since 1,
// deadline 16).

// rel222Floor is rjFloorWorld without a redo jury, with its human dispute due at d8H: the lottery's selection
// withdrawn unless `selected`, its entry filed at `lotteryAt` (none at 0), the debt dated `since`, and the seed
// source of the params set to `source`. It returns the world and the accounts of the primary and the client.
func rel222Floor(t *testing.T, selected bool, lotteryAt int64, since, source uint64) (*fixture, []string, sdk.AccAddress, sdk.AccAddress) {
	t.Helper()
	return rel222FloorOf(t, 5, selected, lotteryAt, since, source)
}

// rel222FloorOf is rel222Floor with `spares` servers of the judge in force.
func rel222FloorOf(t *testing.T, spares int, selected bool, lotteryAt int64, since, source uint64) (*fixture, []string, sdk.AccAddress, sdk.AccAddress) {
	t.Helper()
	f, sp, _ := rjFloorWorld(t, true, spares, true)
	if !selected {
		require.NoError(t, f.keeper.AuditSelected.Remove(f.ctx, "jFloor"))
	}
	if lotteryAt != 0 {
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(lotteryAt, "jFloor")))
	}
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(d8H, "jFloor")))
	require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "jFloor", since))
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.CommitteeSeedSource = source
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return f, sp, sdk.AccAddress([]byte("operator_g8s12_human")), sdk.AccAddress([]byte("client_g8s12_human__"))
}

// C2: a human dispute on a job whose judge is revoked reaches its deadline while the lottery has not drawn the job
// yet, and no redo jury was anchored. The pending lottery is a summons, as in resolveDisputedAudit: the audit is
// drawn again on the judge in force, the 80 000 still held; during a seed outage the deadline moves and the 80 000
// stay held. Before the fix both closed at d8H as never audited, the 80 000 paid to the primary. Twins: a job the
// lottery selected (counted already), and a dispute with neither a selection nor a lottery entry, which still
// closes as never audited, its bond returned (the integrator's decision on choice 1 of R233).
func TestG8Rel222_ADisputeBeforeItsLotteryIsJudgedAgain(t *testing.T) {
	young := uint64(d8H - 10)
	for _, c := range []struct {
		name      string
		selected  bool
		lotteryAt int64
		source    uint64
		want      string // "rejudged", "waiting" or "never audited"
	}{
		{"the lottery due later, a seed", false, d8H + 20, 0, "rejudged"},
		{"the lottery due in this block, a seed outage", false, d8H, 1, "waiting"},
		{"twin: selected by the lottery", true, d8H + 20, 0, "rejudged"},
		{"twin: neither selected nor pending", false, 0, 0, "never audited"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, sp, opAcc, clientAcc := rel222Floor(t, c.selected, c.lotteryAt, young, c.source)
			ctx := d8Ctx(f, d8H)
			require.NoError(t, f.keeper.EndBlock(ctx))
			job := rjJob(t, f, "jFloor")
			held, hErr := f.keeper.HeldFee.Get(f.ctx, "jFloor")
			t.Logf("%s: state=%q judge=%q operator=%d client=%d held=%d lottery=%v", c.name, job.State, job.JudgeModelId,
				e14Udndr(f, opAcc), e14Udndr(f, clientAcc), held, e14PendingAuditOf(t, f, "jFloor"))
			require.Zero(t, e14Udndr(f, clientAcc), "the client is not refunded at the dispute's deadline")
			if c.want == "never audited" {
				require.Contains(t, job.State, "+resolved+judgerevoked")
				require.Equal(t, int64(80000), e14Udndr(f, opAcc), "no jury was ever summoned: the held pay goes to the primary")
				return
			}
			require.NotContains(t, job.State, "resolved", "a summoned audit is not closed at the dispute's deadline")
			require.Zero(t, e14Udndr(f, opAcc), "the primary is not paid without an audit")
			require.NoError(t, hErr)
			require.Equal(t, uint64(80000), held, "the retention stays held")
			if c.want == "waiting" {
				require.Empty(t, rjRejudges(ctx), "no draw on a seed the proposer could choose")
				require.Equal(t, omJudge, job.JudgeModelId)
				require.Equal(t, []int64{d8H + 20}, d8HeightsOf(t, f, f.keeper.PendingAuditResolve, "jFloor"),
					"the deadline moves by the deferral stride")
				return
			}
			require.Equal(t, []string{rjJudge2}, rjRejudges(ctx), "the audit is drawn again on the judge in force")
			require.Equal(t, rjJudge2, job.JudgeModelId)
			require.ElementsMatch(t, sp, s5Seats(t, f, "jFloor"))
			require.Empty(t, e14PendingAuditOf(t, f, "jFloor"), "the lottery entry is withdrawn: no second draw")
		})
	}
}

// rel222Undone is the unwind read in money first, on a world of rjWorld: the stake untouched, the 70 000 held
// refunded to the client, the primary paid nothing, the retention gone, the state that names why, and the jury of
// the revoked judge purged with its clock.
func rel222Undone(t *testing.T, f *fixture, jobId string, before jrMoney) {
	t.Helper()
	after := jrRead(t, f, jobId)
	t.Logf("%s: state=%q stake %d -> %d, payee %d -> %d, client %d -> %d", jobId, s5State(t, f, jobId),
		before.stake, after.stake, before.payee, after.payee, before.client, after.client)
	require.Equal(t, before.stake, after.stake, "no slash: no jury ruled")
	require.Equal(t, before.payee, after.payee, "the primary is paid nothing")
	require.Equal(t, before.client+70000, after.client, "the client gets the retention back")
	_, hErr := f.keeper.HeldFee.Get(f.ctx, jobId)
	require.ErrorIs(t, hErr, collections.ErrNotFound, "the retention is consumed")
	st := s5State(t, f, jobId)
	require.Contains(t, st, "+resolved+unwound")
	require.NotContains(t, st, "judgerevoked")
	require.NotContains(t, st, "clawed")
	_, aErr := f.keeper.AuditCommittee.Get(f.ctx, jobId)
	require.ErrorIs(t, aErr, collections.ErrNotFound, "the jury is purged")
	sealed, rErr := f.keeper.VerdictRounds.Has(f.ctx, jobId)
	require.NoError(t, rErr)
	require.False(t, sealed, "and its clock with it")
}

// C1: the jury of the revoked judge convicted before the revocation; at the deadline (16) the block carries no
// decentralised seed, and the debt (held since 1) is already older than audit_unwind_blocks. A judge in force could
// judge the audit; only the seed is missing, which the proposer of that block controls. The trade is undone: the
// client refunded, the primary paid nothing and not slashed, as the lottery's bound undoes a job whose seed never
// came. Before the fix the audit closed as never audited and the primary was paid the 70 000. The bound of 10 is
// below the floor Params.Validate sets (2 x 10 + 5): it stands for a debt older than the bound at the deadline, which
// the mainnet reaches when a jury is seated less than audit_max_rounds rounds before the bound.
// Twins: a seed in the block (judged again on the judge in force), the job's own judge in force (its jury convicts,
// no seed needed to tally), and no judge in force at all (closed as never audited, the rule before R233).
func TestG8Rel222_AtTheBoundWithoutASeedTheRejudgeUndoesTheTrade(t *testing.T) {
	for _, c := range []struct {
		name           string
		source         uint64
		revoked        bool
		noJudgeInForce bool
	}{
		{"a revoked judge, no seed, the debt past the bound", 1, true, false},
		{"twin: a seed in the block", 0, true, false},
		{"twin: the job's judge in force, no seed", 1, false, false},
		{"twin: no judge in force, no seed", 1, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, srv, ids, ops, _, _ := rjWorld(t, "jX", 5)
			p, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			p.CommitteeSeedSource = c.source
			p.AuditUnwindBlocks = 10
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			before := jrRead(t, f, "jX")
			rjVote(t, f, srv, "jX", ids, ops, jrConvict, 2, 13, 0)
			if c.revoked {
				jrRevoke(f, 14)
			}
			if c.noJudgeInForce {
				rjRevoke(f, rjJudge2, 14)
			}
			ctx := s5At(f, 16).WithEventManager(sdk.NewEventManager())
			require.NoError(t, f.keeper.EndBlock(ctx))
			switch {
			case c.noJudgeInForce:
				jrNeverAudited(t, f, "jX", before)
			case !c.revoked:
				require.Contains(t, s5State(t, f, "jX"), "+resolved+clawed")
				require.Less(t, jrRead(t, f, "jX").stake, before.stake, "a judge in force convicts without a seed")
			case c.source == 0:
				require.Equal(t, []string{rjJudge2}, rjRejudges(ctx))
				require.Equal(t, rjJudge2, rjJob(t, f, "jX").JudgeModelId)
				require.Equal(t, before, jrRead(t, f, "jX"), "nothing moves at the rejudge")
			default:
				require.Empty(t, rjRejudges(ctx))
				rel222Undone(t, f, "jX", before)
			}
		})
	}
}

// Equivalence (the integrator's decision on C1): the same job, its 80 000 held past audit_unwind_blocks during a
// seed outage, undone by the lottery's bound while its judge is in force, by the lottery's bound once its judge is
// revoked (a judge in force with five servers), and by the rejudge's bound once its judge is revoked, ends with the same
// balances in the three: the client, the primary's payee, its stake, the module account, the Treasury, the dispute
// bond, and the same state.
func TestG8Rel222_TheRejudgeBoundUndoesAsTheLotteryBound(t *testing.T) {
	type outcome struct {
		state                    string
		client, operator, module int64
		stake                    uint64
		treasury, bond           uint64
		held                     bool
	}
	run := func(path string) outcome {
		f, _, opAcc, clientAcc := rel222Floor(t, true, 0, 1, 1)
		switch path {
		case "lottery":
			m := f.modelReg.models[omJudge]
			m.RevokedHeight = 0
			f.modelReg.put(m)
			require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(d8H, "jFloor")))
			require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(d8H, "jFloor")))
		case "lottery, judge revoked":
			require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(d8H, "jFloor")))
			require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(d8H, "jFloor")))
		case "rejudge":
		default:
			t.Fatalf("unknown path %q", path)
		}
		mod0 := f.bank.mod[types.ModuleName].AmountOf("udndr").Int64()
		ctx := d8Ctx(f, d8H)
		require.NoError(t, f.keeper.EndBlock(ctx))
		require.Empty(t, rjRejudges(ctx), "no draw without a decentralised seed")
		job := rjJob(t, f, "jFloor")
		m, err := f.keeper.Miner.Get(f.ctx, "mFloor")
		require.NoError(t, err)
		_, hErr := f.keeper.HeldFee.Get(f.ctx, "jFloor")
		o := outcome{
			state: job.State, client: e14Udndr(f, clientAcc), operator: e14Udndr(f, opAcc),
			module: f.bank.mod[types.ModuleName].AmountOf("udndr").Int64() - mod0, stake: m.Stake,
			treasury: e14Pools(f).Treasury, bond: job.DisputeBond, held: hErr == nil,
		}
		t.Logf("%s: %+v", path, o)
		return o
	}
	lottery, lotteryRevoked, rejudge := run("lottery"), run("lottery, judge revoked"), run("rejudge")
	require.Equal(t, "open+paid+optimistic+disputed+resolved+unwound", lottery.state, "premise: the lottery's bound undoes the trade")
	require.Equal(t, int64(80000), lottery.client, "premise: the client is refunded")
	require.Equal(t, lottery, rejudge, "the rejudge's bound undoes the trade as the lottery's bound does")
	require.Equal(t, lottery, lotteryRevoked, "the lottery's bound undoes the trade of a revoked judge as of a judge in force")
}

// The lottery's side of C1, under the same decision of the integrator (at the bound, without a seed, the client is
// refunded and the primary neither paid nor slashed). A job whose judge is revoked waits in the lottery during a
// seed outage, a judge in force beside it; when its debt reaches audit_unwind_blocks the lottery's bound undoes the
// trade, as for a job of a judge in force (audit_unwind.go::unwindSeedOutage). Before the fix it closed as never
// audited, the 80 000 paid to the primary. Since the lottery runs before closeRevokedJudgeAudits in EndBlock, it also
// takes the dispute of C2 during an outage that lasts to the bound. Twin: no judge in force at all, the job closes
// as never audited, as a seed would not change (the G8 exception of unwindRetention).
func TestG8Rel222_TheLotteryBoundOfARevokedJudgeDuringASeedOutage(t *testing.T) {
	for _, c := range []struct {
		name                     string
		disputed, noJudgeInForce bool
	}{
		{"a job the lottery has not drawn", false, false},
		{"the same job under a human dispute due in the same block", true, false},
		{"twin: no judge in force", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, _, opAcc, clientAcc := rel222Floor(t, false, d8H, 1, 1)
			if c.noJudgeInForce {
				rjRevoke(f, rjJudge2, 2)
			}
			if !c.disputed {
				require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(d8H, "jFloor")))
				job := rjJob(t, f, "jFloor")
				job.State, job.Disputer, job.DisputeHeight = "open+paid+optimistic", "", 0
				require.NoError(t, gvSetJob(f, f.ctx, "jFloor", job))
				require.NoError(t, f.keeper.AuditCommittee.Remove(f.ctx, "jFloor__humandispute"))
			}
			require.NoError(t, f.keeper.EndBlock(d8Ctx(f, d8H)))
			t.Logf("%s: state=%q operator=%d client=%d", c.name, s5State(t, f, "jFloor"), e14Udndr(f, opAcc), e14Udndr(f, clientAcc))
			if c.noJudgeInForce {
				require.Contains(t, s5State(t, f, "jFloor"), "+resolved+judgerevoked")
				require.Equal(t, int64(80000), e14Udndr(f, opAcc), "no judge in force: the held pay goes to the primary")
				require.Zero(t, e14Udndr(f, clientAcc))
				return
			}
			require.Contains(t, s5State(t, f, "jFloor"), "+resolved+unwound")
			require.Zero(t, e14Udndr(f, opAcc), "the primary is paid nothing")
			require.Equal(t, int64(80000), e14Udndr(f, clientAcc), "the client gets the retention back")
		})
	}
}

// R1 of the short money review of C1 (relecture-c1-argent.md; from its TestRelC1_LotteryBelowFloorSeedLever): a job
// of a revoked judge whose judge in force has only three servers in the job's pool, below the floor, its debt past
// the bound at d8H. Below the floor the audit falls back to never audited, whatever the seed: the seat count of a draw
// does not depend on the seed (audit_committee.go::drawMembersWithDomain), so the floor is tested first and the
// proposer of the block at the bound chooses nothing. With a seed and without, the lottery closes the job as never
// audited, the 80 000 paid to the primary. Before the fix, without a seed, the trade was undone, the client refunded.
func TestG8Rel222_BelowTheFloorTheLotteryBoundDoesNotDependOnTheSeed(t *testing.T) {
	type outcome struct {
		state            string
		client, operator int64
		held             bool
	}
	run := func(source uint64) outcome {
		f, _, opAcc, clientAcc := rel222FloorOf(t, 3, true, d8H, 1, source)
		require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(d8H, "jFloor")))
		job := rjJob(t, f, "jFloor")
		job.State, job.Disputer, job.DisputeHeight = "open+paid+optimistic", "", 0
		require.NoError(t, gvSetJob(f, f.ctx, "jFloor", job))
		require.NoError(t, f.keeper.AuditCommittee.Remove(f.ctx, "jFloor__humandispute"))
		for _, h := range []int64{d8H, d8H + 20, d8H + 40, d8H + 260} {
			require.NoError(t, f.keeper.EndBlock(d8Ctx(f, h)))
		}
		_, hErr := f.keeper.HeldFee.Get(f.ctx, "jFloor")
		o := outcome{state: rjJob(t, f, "jFloor").State, client: e14Udndr(f, clientAcc), operator: e14Udndr(f, opAcc), held: hErr == nil}
		t.Logf("source %d: %+v", source, o)
		return o
	}
	withSeed, withoutSeed := run(0), run(1)
	require.Equal(t, "open+paid+optimistic+resolved+judgerevoked", withSeed.state, "premise: with a seed, below the floor, never audited")
	require.Equal(t, int64(80000), withSeed.operator, "premise: the held pay goes to the primary")
	require.Equal(t, withSeed, withoutSeed, "the seed changes nothing below the floor")
}

// R1, the rejudge's side (from TestRelC1_RejudgeBelowFloorSeedLever): the jury of the revoked judge convicted before
// the revocation, the judge in force has three servers in the job's pool, below the floor, and the debt is past the
// bound at the deadline (16). With a seed and without, the audit closes as never audited at 16, the 70 000 paid to the
// primary, its stake intact; before the fix, without a seed, the trade was undone, the client refunded.
func TestG8Rel222_BelowTheFloorTheRejudgeDoesNotDependOnTheSeed(t *testing.T) {
	for _, source := range []uint64{0, 1} {
		t.Run(fmt.Sprintf("seed source %d", source), func(t *testing.T) {
			f, srv, ids, ops, _, _ := rjWorld(t, "jX", 3)
			p, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			p.CommitteeSeedSource = source
			p.AuditUnwindBlocks = 10
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			before := jrRead(t, f, "jX")
			rjVote(t, f, srv, "jX", ids, ops, jrConvict, 2, 13, 0)
			jrRevoke(f, 14)
			ctx := s5At(f, 16).WithEventManager(sdk.NewEventManager())
			require.NoError(t, f.keeper.EndBlock(ctx))
			require.Empty(t, rjRejudges(ctx), "no jury of the judge in force at the floor")
			jrNeverAudited(t, f, "jX", before)
		})
	}
}
