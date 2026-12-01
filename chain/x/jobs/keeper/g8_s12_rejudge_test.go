package keeper_test

import (
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// G8, follow-up s12 (R233): an audit whose judge model is revoked is judged again with the judge in force, and
// otherwise closes as never audited, or is undone at the stranded-retention bound while it waits for a seed
// (audit_judge_revoked.go::rejudgeRevokedAudit lists the cases). The benches start from the worlds of
// g8_judge_revoked_test.go (a sealed jury of five on the judge omJudge, anchored at 1, commit phase to 11, reveal
// 12 to 16, deadline 16, a primary staked 1 000 000 and 70 000 of its pay held for a client at zero) and add the
// judge in force, rjJudge2 (activated at 5), with five declared judges that list it: the jury a rejudge draws.
// A rejudge at 16 opens a new sealed round on that jury: commit phase to 26, reveal 27 to 31, deadline 31.

const (
	rjJudge2 = "judge-two"
	rjJudge3 = "judge-three"
)

// rjJudge registers a judge model that activates at `activate`.
func rjJudge(f *fixture, id string, activate int64) {
	m := testModel(id, mrtypes.ModelKind_MODEL_KIND_JUDGE)
	m.ActivateHeight = activate
	f.modelReg.put(m)
}

// rjRevoke records the revocation of model `id` at height `h`, as MsgRevokeModel does.
func rjRevoke(f *fixture, id string, h int64) {
	m := f.modelReg.models[id]
	m.RevokedHeight = h
	f.modelReg.put(m)
}

// rjSpares registers `n` declared judges, outside the job, that list `judges` and the embedder from height 0, in
// the order of `order` (nil: 0 to n-1). They are the candidates of a rejudge.
func rjSpares(t *testing.T, f *fixture, jobId string, n int, order []int, judges ...string) ([]string, []string) {
	t.Helper()
	if order == nil {
		for i := 0; i < n; i++ {
			order = append(order, i)
		}
	}
	ids, ops := make([]string, n), make([]string, n)
	for _, i := range order {
		ids[i] = fmt.Sprintf("y59-%s-%d", jobId, i)
		ops[i] = a59Miner(t, f, ids[i], 1000)
		a59Declare(t, f, 1, ids[i])
		m, err := f.keeper.Miner.Get(f.ctx, ids[i])
		require.NoError(t, err)
		serve(t, f, m, 0, append([]string{omEmbed}, judges...)...)
	}
	return ids, ops
}

// rjWorld is jrSealed with the judge in force rjJudge2 and `spares` judges that serve it. The primary serves
// it too: only the exclusion of the job's parties keeps it off the jury that judges it.
func rjWorld(t *testing.T, jobId string, spares int) (*fixture, types.MsgServer, []string, []string, []string, []string) {
	t.Helper()
	f, srv, ids, ops := jrSealed(t, jobId, true, false)
	rjJudge(f, rjJudge2, 5)
	sp, spOps := rjSpares(t, f, jobId, spares, nil, rjJudge2)
	prim, err := f.keeper.Miner.Get(f.ctx, "p59-"+jobId)
	require.NoError(t, err)
	serve(t, f, prim, 0, omEmbed, rjJudge2)
	return f, srv, ids, ops, sp, spOps
}

// rjVote seals at `sealAt` and reveals at `revealAt` the votes of `ids` on round 1 of the audit jury of `jobId`.
func rjVote(t *testing.T, f *fixture, srv types.MsgServer, jobId string, ids, ops []string, votes []types.VerdictVote, sealAt, revealAt int64, salt int) {
	t.Helper()
	for i, id := range ids {
		require.NoError(t, s5Seal(f, srv, sealAt, jobId, id, ops[i], votes[i], s5Salt(salt+i)), "seal of %s", id)
	}
	for i, id := range ids {
		require.NoError(t, s5Reveal(f, srv, revealAt, jobId, id, ops[i], votes[i], s5Salt(salt+i)), "reveal of %s", id)
	}
}

func rjJob(t *testing.T, f *fixture, jobId string) types.Job {
	t.Helper()
	job, err := f.keeper.Job.Get(f.ctx, jobId)
	require.NoError(t, err)
	return job
}

// rjRejudges counts the audit_rejudged events of a context and returns the judges they name.
func rjRejudges(ctx sdk.Context) []string {
	var judges []string
	for _, e := range ctx.EventManager().Events() {
		if e.Type != "audit_rejudged" {
			continue
		}
		for _, a := range e.Attributes {
			if a.Key == "judge_model_id" {
				judges = append(judges, a.Value)
			}
		}
	}
	return judges
}

// rjRejudged is the state right after a rejudge at 16: nothing moved, the job is frozen on the judge in force,
// the jury is the one drawn on it, with a fresh clock, and the deadline is the end of its reveal phase.
func rjRejudged(t *testing.T, f *fixture, jobId, judge string, jury []string, before jrMoney, at int64) {
	t.Helper()
	job := rjJob(t, f, jobId)
	require.Equal(t, judge, job.JudgeModelId, "the job is frozen on the judge in force")
	require.NotContains(t, job.State, "resolved", "the audit is open again, not closed")
	require.Equal(t, before, jrRead(t, f, jobId), "nothing moves at the rejudge")
	held, err := f.keeper.HeldFee.Get(f.ctx, jobId)
	require.NoError(t, err)
	require.Equal(t, uint64(70000), held, "the retention stays held for the new jury")
	require.ElementsMatch(t, jury, s5Seats(t, f, jobId), "the new jury is drawn on the judge in force")
	r, err := f.keeper.VerdictRounds.Get(f.ctx, jobId)
	require.NoError(t, err)
	require.Equal(t, uint64(1), r.Round)
	require.Equal(t, at+10, r.CommitEnd)
	require.Equal(t, at+15, r.RevealEnd)
	due, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(at+15, jobId))
	require.NoError(t, err)
	require.True(t, due, "the deadline is the end of the new reveal phase")
}

// The cheater: the jury of the revoked judge convicted before the revocation, and decides nothing; the jury of the
// judge in force convicts it again, and it is slashed and the client refunded exactly as its twin judged by a judge
// in force (TestG8S1_AJudgeInForceStillDecidesItsAudit/sealed). Before R233 the audit closed at 16 as never
// audited, the primary paid.
func TestG8S12_ACheaterConvictedByTheNewJuryIsSlashedAsByAJudgeInForce(t *testing.T) {
	// The twin keeps its judge in force, beside the same judge rjJudge2 and its servers: no rejudge.
	ft, srvT, idsT, opsT, _, _ := rjWorld(t, "jF", 5)
	beforeT := jrRead(t, ft, "jF")
	rjVote(t, ft, srvT, "jF", idsT, opsT, jrConvict, 2, 13, 0)
	ctxT := s5At(ft, 16).WithEventManager(sdk.NewEventManager())
	require.NoError(t, ft.keeper.EndBlock(ctxT))
	afterT := jrRead(t, ft, "jF")
	require.Contains(t, s5State(t, ft, "jF"), "+resolved+clawed+quorum", "premise: the twin convicts")
	require.Empty(t, rjRejudges(ctxT), "a judge in force is not replaced by a later one")
	require.Equal(t, omJudge, rjJob(t, ft, "jF").JudgeModelId)

	f, srv, ids, ops, sp, spOps := rjWorld(t, "jW", 5)
	before := jrRead(t, f, "jW")
	rjVote(t, f, srv, "jW", ids, ops, jrConvict, 2, 13, 0)
	jrRevoke(f, 14)
	ctx := s5At(f, 16).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlock(ctx))
	rjRejudged(t, f, "jW", rjJudge2, sp, before, 16)
	require.Equal(t, []string{rjJudge2}, rjRejudges(ctx))

	rjVote(t, f, srv, "jW", sp, spOps, jrConvict, 17, 27, 10)
	require.NoError(t, f.keeper.EndBlock(s5At(f, 31)))
	after := jrRead(t, f, "jW")
	t.Logf("jW: state=%q stake %d -> %d, client %d -> %d, payee %d -> %d", s5State(t, f, "jW"),
		before.stake, after.stake, before.client, after.client, before.payee, after.payee)
	require.Contains(t, s5State(t, f, "jW"), "+resolved+clawed+quorum")
	require.Equal(t, afterT.stake, after.stake, "slashed as the twin")
	require.Equal(t, afterT.client-beforeT.client, after.client-before.client, "the client refunded as the twin")
	require.Equal(t, afterT.payee-beforeT.payee, after.payee-before.payee, "the primary paid as the twin")
	_, hErr := f.keeper.HeldFee.Get(f.ctx, "jW")
	require.ErrorIs(t, hErr, collections.ErrNotFound)
}

// The honest primary: the jury of the revoked judge voted against it, the jury of the judge in force vindicates
// it, and it is paid in full, its stake untouched. A revoked judge punishes nobody.
func TestG8S12_AnHonestPrimaryIsNotPunishedByARevokedJudge(t *testing.T) {
	f, srv, ids, ops, sp, spOps := rjWorld(t, "jV", 5)
	before := jrRead(t, f, "jV")
	all := []types.VerdictVote{vInv, vInv, vInv, vInv, vInv}
	rjVote(t, f, srv, "jV", ids, ops, all, 2, 13, 0)
	jrRevoke(f, 14)
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	rjRejudged(t, f, "jV", rjJudge2, sp, before, 16)

	rjVote(t, f, srv, "jV", sp, spOps, []types.VerdictVote{vVal, vVal, vVal, vVal, vVal}, 17, 27, 10)
	require.NoError(t, f.keeper.EndBlock(s5At(f, 31)))
	after := jrRead(t, f, "jV")
	require.Contains(t, s5State(t, f, "jV"), "+resolved+vindicated+quorum")
	require.Equal(t, before.stake, after.stake, "no slash")
	require.Equal(t, before.payee+70000, after.payee, "the held pay is released to the primary")
	require.Equal(t, before.client, after.client, "the client is not refunded: the work was right")
}

// The fallback: with no judge in force, or a judge in force that no candidate serves, or too few for the jury
// floor, the audit closes as never audited at its deadline, as before R233. So does a dispute that summoned no
// jury (nothing to judge again), and a jury in the open, which an enforced registry no longer opens
// (types/params_judges.go::Params.validateJudges).
func TestG8S12_WithoutAJuryOfTheJudgeInForceTheAuditClosesAsNeverAudited(t *testing.T) {
	for _, c := range []struct {
		name    string
		judge   bool
		spares  int
		revoked bool // the judge in force carries a revocation height above the current one (a hand-written import)
	}{{"no judge in force", false, 5, false}, {"no candidate serves the judge in force", true, 0, false},
		{"below the jury floor", true, 3, false}, {"a judge in force whose revocation is recorded", true, 5, true}} {
		t.Run(c.name, func(t *testing.T) {
			f, srv, ids, ops := jrSealed(t, "jN", true, false)
			if c.judge {
				rjJudge(f, rjJudge2, 5)
			}
			if c.revoked {
				rjRevoke(f, rjJudge2, 100)
			}
			rjSpares(t, f, "jN", c.spares, nil, rjJudge2)
			before := jrRead(t, f, "jN")
			rjVote(t, f, srv, "jN", ids, ops, jrConvict, 2, 13, 0)
			jrRevoke(f, 14)
			ctx := s5At(f, 16).WithEventManager(sdk.NewEventManager())
			require.NoError(t, f.keeper.EndBlock(ctx))
			jrNeverAudited(t, f, "jN", before)
			require.Empty(t, rjRejudges(ctx))
			require.Equal(t, omJudge, rjJob(t, f, "jN").JudgeModelId, "the job keeps its judge")
		})
	}
	for _, c := range []struct {
		name   string
		sealed bool
		jury   bool
	}{{"a dispute that summoned no jury", true, false}, {"a jury in the open", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			f := initFixture(t)
			a59Audit(t, f, "jQ", 5, 6)
			jrArm(t, f, "jQ", true, false)
			if c.sealed {
				s5Params(t, f)
			}
			if !c.jury {
				require.NoError(t, f.keeper.AuditCommittee.Remove(f.ctx, "jQ"))
				disp := ssAddr20(t, f, "disputer_g8s12_none")
				job := rjJob(t, f, "jQ")
				job.Disputer, job.DisputeHeight = disp, 1
				require.NoError(t, gvSetJob(f, f.ctx, "jQ", job))
				require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jQ__humandispute", disp))
			}
			rjJudge(f, rjJudge2, 5)
			rjSpares(t, f, "jQ", 5, nil, rjJudge2)
			jrRevoke(f, 3)
			before := jrRead(t, f, "jQ")
			ctx := aeCtx6(f).WithEventManager(sdk.NewEventManager())
			require.NoError(t, f.keeper.EndBlock(ctx))
			jrNeverAudited(t, f, "jQ", before)
			require.Empty(t, rjRejudges(ctx))
		})
	}
}

// The judges' pay: the units the jury of the revoked judge revealed before the revocation stay due (R234) and are
// not counted again; a seal of that jury cannot be opened in the new round; the new jury is paid by the ordinary
// rule, one unit per judgement revealed in time.
func TestG8S12_NoJudgeSeatIsPaidTwice(t *testing.T) {
	f, srv, ids, ops, sp, spOps := rjWorld(t, "jU", 5)
	rjVote(t, f, srv, "jU", ids, ops, jrConvict, 2, 13, 0)
	jrRevoke(f, 14)
	unitsOf := func(set []string) []uint64 {
		out := make([]uint64, len(set))
		for i, id := range set {
			out[i] = jrUnits(t, f, id)
		}
		return out
	}
	first := unitsOf(ids)
	require.Equal(t, []uint64{1, 1, 1, 1, 0}, first, "premise: four judgements revealed in time, one abstention")
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	require.Equal(t, first, unitsOf(ids), "the rejudge counts no unit")
	for i, id := range ids {
		err := s5Reveal(f, srv, 27, "jU", id, ops[i], jrConvict[i], s5Salt(i))
		require.Error(t, err, "a seal of the revoked judge's jury is not opened in the new round")
	}
	rjVote(t, f, srv, "jU", sp, spOps, jrConvict, 17, 27, 10)
	require.Equal(t, []uint64{1, 1, 1, 1, 0}, unitsOf(sp), "one unit per judgement of the new jury")
	require.NoError(t, f.keeper.EndBlock(s5At(f, 31)))
	require.Contains(t, s5State(t, f, "jU"), "+resolved+clawed+quorum")
	require.Equal(t, first, unitsOf(ids), "the units of the first jury are neither paid again nor taken back")
	require.Equal(t, []uint64{1, 1, 1, 1, 0}, unitsOf(sp))
}

// The bound: a rejudge moves the job to a judge that is not revoked, a revocation cannot be undone and an id is
// never registered twice, so every rejudge spends one judge model of the registry. Two entries of the deadline in
// one block rejudge once; the judge in force revoked in its turn hands the audit to the next one; with none left
// the audit closes as never audited.
func TestG8S12_ARejudgeSpendsAJudgeModelAndCannotLoop(t *testing.T) {
	f, srv, ids, ops := jrSealed(t, "jB", true, false)
	rjJudge(f, rjJudge2, 5)
	rjJudge(f, rjJudge3, 20)
	sp, spOps := rjSpares(t, f, "jB", 5, nil, rjJudge2, rjJudge3)
	before := jrRead(t, f, "jB")
	rjVote(t, f, srv, "jB", ids, ops, jrConvict, 2, 13, 0)
	jrRevoke(f, 14)
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(15), "jB")))
	ctx := s5At(f, 16).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlock(ctx))
	require.Equal(t, []string{rjJudge2}, rjRejudges(ctx), "two entries due in one block: one rejudge")
	rjRejudged(t, f, "jB", rjJudge2, sp, before, 16)

	rjRevoke(f, rjJudge2, 20)
	for i, id := range sp {
		err := s5Seal(f, srv, 21, "jB", id, spOps[i], vInv, s5Salt(20+i))
		require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the judge in force, revoked in its turn, takes no seal")
	}
	ctx = s5At(f, 31).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlock(ctx))
	require.Equal(t, []string{rjJudge3}, rjRejudges(ctx), "handed to the next judge in force")
	rjRejudged(t, f, "jB", rjJudge3, sp, before, 31)
	for _, id := range sp {
		require.Zero(t, a59Missed(t, f, id), "a seat a revoked judge could not fill is not billed at the rejudge")
	}

	rjRevoke(f, rjJudge3, 35)
	ctx = s5At(f, 46).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlock(ctx))
	require.Empty(t, rjRejudges(ctx), "no judge left in force")
	jrNeverAudited(t, f, "jB", before)
}

// A human dispute that summoned no jury, on a job whose judge is revoked, while a judge in force could seat one:
// nothing to judge again, the audit closes as never audited and the bond goes back to the disputer, to the
// udndr (the integrator's decision on choice 1 of R233). The Treasury does not move, and the module account
// moves by the bond and nothing else: the twin without a bond closes the same way.
func TestG8S12_ADisputeThatSummonedNoJuryGivesItsBondBack(t *testing.T) {
	const bond = 30_000_000 // the mainnet dispute_bond
	run := func(bond uint64) (state string, disputer, module int64, treasury uint64, left uint64) {
		f := initFixture(t)
		a59Audit(t, f, "jK", 5, 6)
		jrArm(t, f, "jK", true, false)
		s5Params(t, f)
		require.NoError(t, f.keeper.AuditCommittee.Remove(f.ctx, "jK"))
		dispAcc := sdk.AccAddress([]byte("disputer_g8s12_bond_"))
		disp, err := f.addressCodec.BytesToString(dispAcc)
		require.NoError(t, err)
		f.bank.setBalance(dispAcc, sdk.NewCoins())
		job := rjJob(t, f, "jK")
		job.Disputer, job.DisputeHeight, job.DisputeBond = disp, 1, bond
		require.NoError(t, gvSetJob(f, f.ctx, "jK", job))
		require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jK__humandispute", disp))
		rjJudge(f, rjJudge2, 5)
		rjSpares(t, f, "jK", 5, nil, rjJudge2)
		jrRevoke(f, 3)
		before := jrRead(t, f, "jK")
		mod0 := f.bank.mod[types.ModuleName].AmountOf("udndr").Int64()
		tre0 := e14Pools(f).Treasury
		ctx := aeCtx6(f).WithEventManager(sdk.NewEventManager())
		require.NoError(t, f.keeper.EndBlock(ctx))
		require.Empty(t, rjRejudges(ctx), "no jury was summoned: nothing to judge again")
		jrNeverAudited(t, f, "jK", before)
		require.Equal(t, tre0, e14Pools(f).Treasury, "the Treasury does not move")
		return s5State(t, f, "jK"), e14Udndr(f, dispAcc), f.bank.mod[types.ModuleName].AmountOf("udndr").Int64() - mod0,
			e14Pools(f).Treasury, rjJob(t, f, "jK").DisputeBond
	}
	state, disputer, module, treasury, left := run(bond)
	stateT, disputerT, moduleT, treasuryT, _ := run(0)
	require.Equal(t, stateT, state)
	require.Equal(t, int64(bond), disputer, "the bond goes back to the disputer, to the udndr")
	require.Zero(t, disputerT)
	require.Zero(t, left, "consumed on the job")
	require.Equal(t, moduleT-bond, module, "the module account moves by the bond and nothing else")
	require.Equal(t, treasuryT, treasury)
}

// Determinism: the same world built with its candidates written in another order seats the same jury, in the same
// order, on the same clock.
func TestG8S12_TheRejudgeIsDeterministic(t *testing.T) {
	run := func(order []int) ([]string, types.VerdictRound, string) {
		f, srv, ids, ops := jrSealed(t, "jD", true, false)
		rjJudge(f, rjJudge2, 5)
		rjSpares(t, f, "jD", 7, order, rjJudge2)
		rjVote(t, f, srv, "jD", ids, ops, jrConvict, 2, 13, 0)
		jrRevoke(f, 14)
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		r, err := f.keeper.VerdictRounds.Get(f.ctx, "jD")
		require.NoError(t, err)
		return s5Seats(t, f, "jD"), r, rjJob(t, f, "jD").JudgeModelId
	}
	seatsA, roundA, judgeA := run(nil)
	seatsB, roundB, judgeB := run([]int{6, 5, 4, 3, 2, 1, 0})
	require.Len(t, seatsA, 7)
	require.Equal(t, seatsA, seatsB)
	require.Equal(t, roundA, roundB)
	require.Equal(t, judgeA, judgeB)
}

// Below the jury floor: a job the lottery selected and could not seat on its revoked judge is drawn on the judge in
// force when that judge's servers make a jury at the floor, and its audit opens on them, the retention still held.
// Twins: too few servers of the judge in force, or none in force, and the job is closed as never audited once its
// debt reaches audit_unwind_blocks, as before R233; and a job whose own judge is not revoked keeps it, beside a
// later judge with servers, and is unwound below the floor as before.
func TestG8S12_BelowTheJuryFloorTheLotteryDrawsOnTheJudgeInForce(t *testing.T) {
	for _, c := range []struct {
		name   string
		judge  bool
		spares int
		drawn  bool
		kept   bool // the job's own judge is not revoked
	}{{"a jury of the judge in force", true, 5, true, false}, {"too few servers of the judge in force", true, 3, false, false},
		{"no judge in force", false, 5, false, false}, {"the job's own judge is not revoked", true, 5, false, true}} {
		t.Run(c.name, func(t *testing.T) {
			f := initFixture(t)
			p := d8Params(t, 500)
			p.EnforceModelRegistry = true
			p.SealedVerdicts, p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = true, 10, 5, 1
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			f.modelReg.put(testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT))
			f.modelReg.put(testModel(omJudge, mrtypes.ModelKind_MODEL_KIND_JUDGE))
			f.modelReg.put(testModel(omEmbed, mrtypes.ModelKind_MODEL_KIND_EMBEDDING))
			if !c.kept {
				jrRevoke(f, 1)
			}
			if c.judge {
				rjJudge(f, rjJudge2, 5)
			}
			aeFundModule(f)
			clientAcc, client := d8Account(t, f, "client_g8s12_floor__")
			opAcc, op := d8Account(t, f, "operator_g8s12_floor")
			require.NoError(t, gvSetMiner(f, f.ctx, "mFloor", types.Miner{MinerId: "mFloor", Operator: op, Stake: aeStake}))
			sp, _ := rjSpares(t, f, "jFloor", c.spares, nil, rjJudge2)
			rjRecentAtD8H(t, f, sp)
			require.NoError(t, gvSetJob(f, f.ctx, "jFloor", types.Job{
				JobId: "jFloor", State: "open+paid+optimistic", MinerId: "mFloor", Client: client, Fee: 100000,
				ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed,
			}))
			require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jFloor", 80000))
			require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "jFloor", 1))
			require.NoError(t, f.keeper.AuditSelected.Set(f.ctx, "jFloor"))
			require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(d8H, "jFloor")))

			require.NoError(t, f.keeper.EndBlock(d8Ctx(f, d8H)))
			job := rjJob(t, f, "jFloor")
			t.Logf("%s: state=%q judge=%q client=%d operator=%d", c.name, job.State, job.JudgeModelId, e14Udndr(f, clientAcc), e14Udndr(f, opAcc))
			if c.kept {
				require.Equal(t, omJudge, job.JudgeModelId, "a judge in force is kept")
				require.Contains(t, job.State, "+resolved+unwound", "below the floor at the bound: the ordinary unwind")
				require.Equal(t, int64(80000), e14Udndr(f, clientAcc), "the client gets the retention back")
				return
			}
			if !c.drawn {
				require.Contains(t, job.State, "+resolved+judgerevoked")
				require.Equal(t, int64(80000), e14Udndr(f, opAcc), "the held pay goes to the primary")
				return
			}
			require.Equal(t, rjJudge2, job.JudgeModelId, "the job is frozen on the judge in force")
			require.NotContains(t, job.State, "resolved")
			require.Contains(t, job.State, "+disputed", "the audit is open")
			require.ElementsMatch(t, sp, s5Seats(t, f, "jFloor"))
			held, err := f.keeper.HeldFee.Get(f.ctx, "jFloor")
			require.NoError(t, err)
			require.Equal(t, uint64(80000), held, "the retention waits for the jury")
			require.Empty(t, e14PendingAuditOf(t, f, "jFloor"), "the lottery has drawn it")
			selected, err := f.keeper.AuditSelected.Has(f.ctx, "jFloor")
			require.NoError(t, err)
			require.False(t, selected)
			r, err := f.keeper.VerdictRounds.Get(f.ctx, "jFloor")
			require.NoError(t, err)
			require.Equal(t, d8H+10, r.CommitEnd)
			require.Equal(t, int64(0), e14Udndr(f, clientAcc))
			require.Equal(t, int64(0), e14Udndr(f, opAcc))
		})
	}
}

// rjRecentAtD8H keeps the servers `ids` of a world that runs at d8H jurors there. d8H is beyond the compiled juror
// freshness window (three days of blocks at the target interval, keeper/miner_vitality.go::jurorFreshnessBlocks)
// for servers registered at 0 and declared at 1: still registered at 0, inside the pool the job froze, they
// commit and declare ten blocks before d8H.
func rjRecentAtD8H(t *testing.T, f *fixture, ids []string) {
	t.Helper()
	for _, id := range ids {
		require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, id, uint64(d8H)-10))
		a59Declare(t, f, uint64(d8H)-10, id)
	}
}

// rjFloorWorld is the world of the lottery below the jury floor: the primary mFloor alone besides `spares`
// declared judges that serve the judge in force rjJudge2 (registered when `judge`), the job jFloor frozen on
// the revoked judge, selected by the lottery and due at d8H, 80 000 held since 1, and a human dispute with a
// sealed redo jury of three anchored while the judge was in force (none when `noRedo`).
func rjFloorWorld(t *testing.T, judge bool, spares int, noRedo ...bool) (*fixture, []string, string) {
	t.Helper()
	f := initFixture(t)
	p := d8Params(t, 500)
	p.EnforceModelRegistry = true
	p.SealedVerdicts, p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = true, 10, 5, 1
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	f.modelReg.put(testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT))
	f.modelReg.put(testModel(omJudge, mrtypes.ModelKind_MODEL_KIND_JUDGE))
	f.modelReg.put(testModel(omEmbed, mrtypes.ModelKind_MODEL_KIND_EMBEDDING))
	if judge {
		rjJudge(f, rjJudge2, 5)
	}
	aeFundModule(f)
	_, client := d8Account(t, f, "client_g8s12_human__")
	_, op := d8Account(t, f, "operator_g8s12_human")
	disp := ssAddr20(t, f, "disputer_g8s12_human")
	require.NoError(t, gvSetMiner(f, f.ctx, "mFloor", types.Miner{MinerId: "mFloor", Operator: op, Stake: aeStake}))
	sp, _ := rjSpares(t, f, "jFloor", spares, nil, rjJudge2)
	rjRecentAtD8H(t, f, sp)
	require.NoError(t, gvSetJob(f, f.ctx, "jFloor", types.Job{
		JobId: "jFloor", State: "open+paid+optimistic+disputed", MinerId: "mFloor", Client: client, Fee: 100000,
		ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed, Disputer: disp, DisputeHeight: 1,
	}))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jFloor", 80000))
	require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "jFloor", 1))
	require.NoError(t, f.keeper.AuditSelected.Set(f.ctx, "jFloor"))
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jFloor__humandispute", disp))
	if len(noRedo) == 0 || !noRedo[0] {
		redo := []string{"r59-0", "r59-1", "r59-2"}
		for _, id := range redo {
			a59Miner(t, f, id, 1000)
		}
		redoAnchor(f, t, "jFloor", redo...)
		_, err := f.keeper.OpenSealedRoundForTest(f.ctx, keeper.RedoAnchorKeyForTest("jFloor"), 1, p)
		require.NoError(t, err)
	}
	jrRevoke(f, 2)
	return f, sp, disp
}

// rjHumanKept checks the state a rejudge leaves on the human dispute of jFloor: the jury of the judge in force,
// the redo jury of the revoked judge gone with its clock, the origin of the dispute kept, the lottery done.
func rjHumanKept(t *testing.T, f *fixture, sp []string, disp string) {
	t.Helper()
	require.Equal(t, rjJudge2, rjJob(t, f, "jFloor").JudgeModelId)
	require.ElementsMatch(t, sp, s5Seats(t, f, "jFloor"))
	_, rErr := f.keeper.AuditCommittee.Get(f.ctx, keeper.RedoAnchorKeyForTest("jFloor"))
	require.ErrorIs(t, rErr, collections.ErrNotFound, "the redo jury of the revoked judge is purged")
	redoClock, err := f.keeper.VerdictRounds.Has(f.ctx, keeper.RedoAnchorKeyForTest("jFloor"))
	require.NoError(t, err)
	require.False(t, redoClock, "and its clock")
	human, err := f.keeper.AuditCommittee.Get(f.ctx, "jFloor__humandispute")
	require.NoError(t, err)
	require.Equal(t, disp, human, "the dispute keeps its origin")
	require.Empty(t, e14PendingAuditOf(t, f, "jFloor"), "no second draw of the lottery")
	selected, err := f.keeper.AuditSelected.Has(f.ctx, "jFloor")
	require.NoError(t, err)
	require.False(t, selected)
}

// The two entries of a rejudge on one job: a job the lottery selected, disputed by a human whose redo jury was
// anchored under the revoked judge. At the dispute's deadline (closeRevokedJudgeAudits) the audit is drawn on the
// judge in force and leaves the lottery, whose second draw would replace that jury or release the pay; in the
// lottery (drawOnTheJudgeInForce) the same job is drawn on the judge in force and the redo jury is purged, whose
// votes would decide again once the job names a judge in force.
func TestG8S12_BothEntriesPurgeTheRevokedJudgesJuriesAndLeaveTheLottery(t *testing.T) {
	t.Run("at the dispute's deadline", func(t *testing.T) {
		f, sp, disp := rjFloorWorld(t, true, 5)
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(d8H+20, "jFloor")))
		require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(d8H, "jFloor")))
		ctx := d8Ctx(f, d8H)
		require.NoError(t, f.keeper.EndBlock(ctx))
		require.Equal(t, []string{rjJudge2}, rjRejudges(ctx))
		rjHumanKept(t, f, sp, disp)
		r, err := f.keeper.VerdictRounds.Get(f.ctx, "jFloor")
		require.NoError(t, err)
		due, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(r.RevealEnd, "jFloor"))
		require.NoError(t, err)
		require.True(t, due)
	})
	t.Run("at the dispute's deadline, selected and no jury anchored", func(t *testing.T) {
		f, sp, disp := rjFloorWorld(t, true, 5, true)
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(d8H+20, "jFloor")))
		require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(d8H, "jFloor")))
		ctx := d8Ctx(f, d8H)
		require.NoError(t, f.keeper.EndBlock(ctx))
		require.Equal(t, []string{rjJudge2}, rjRejudges(ctx), "the lottery's selection summoned a jury: it is drawn again")
		rjHumanKept(t, f, sp, disp)
	})
	t.Run("in the lottery", func(t *testing.T) {
		f, sp, disp := rjFloorWorld(t, true, 5)
		require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(d8H, "jFloor")))
		ctx := d8Ctx(f, d8H)
		require.NoError(t, f.keeper.EndBlock(ctx))
		require.Equal(t, []string{rjJudge2}, rjRejudges(ctx))
		rjHumanKept(t, f, sp, disp)
	})
	for _, c := range []struct {
		name   string
		judge  bool
		spares int
	}{{"no judge in force: the lottery keeps the job as before", false, 5}, {"too few servers: the lottery keeps the job as before", true, 3}} {
		t.Run(c.name, func(t *testing.T) {
			f, _, _ := rjFloorWorld(t, c.judge, c.spares)
			require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "jFloor", uint64(d8H-10)))
			require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(d8H, "jFloor")))
			require.NoError(t, f.keeper.EndBlock(d8Ctx(f, d8H)))
			require.Equal(t, omJudge, rjJob(t, f, "jFloor").JudgeModelId)
			require.NotEmpty(t, e14PendingAuditOf(t, f, "jFloor"), "deferred below the floor, as before")
			redo, err := f.keeper.AuditCommittee.Get(f.ctx, keeper.RedoAnchorKeyForTest("jFloor"))
			require.NoError(t, err)
			require.NotEmpty(t, redo, "nothing is purged without a rejudge")
		})
	}
}

// The redundant settlement: a dispute of a redundant job is decided by its deadline, innocence by default, whatever
// the judge; a judge in force changes nothing there, and the job is not re-frozen.
func TestG8S12_ARedundantJobsDisputeIsNotRejudged(t *testing.T) {
	f := initFixture(t)
	a59Audit(t, f, "jM", 5, 6)
	jrArm(t, f, "jM", true, true)
	rjJudge(f, rjJudge2, 5)
	rjSpares(t, f, "jM", 5, nil, rjJudge2)
	job := rjJob(t, f, "jM")
	job.State = "open+paid+disputed"
	require.NoError(t, gvSetJob(f, f.ctx, "jM", job))
	before := jrRead(t, f, "jM")
	ctx := aeCtx6(f).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlock(ctx))
	require.Equal(t, "open+paid+disputed+resolved", s5State(t, f, "jM"))
	require.Equal(t, before, jrRead(t, f, "jM"))
	require.Equal(t, omJudge, rjJob(t, f, "jM").JudgeModelId)
	require.Empty(t, rjRejudges(ctx))
}

// A human dispute: its sealed redo jury voted while the judge was in force, the judge is revoked, and at the
// dispute's deadline the audit is drawn again as an audit jury of the judge in force; a permissionless adjudication
// concludes it once its seals are opened, and the disputer is right: the primary slashed, the client refunded, the
// bond returned with its reward.
func TestG8S12_AHumanDisputeIsRejudgedAndAdjudicated(t *testing.T) {
	f, srv, ids, ops, disp := s5RedoCase(t, "open+paid+optimistic+disputed")
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.EnforceModelRegistry = true
	p.JudgePayMode = types.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	f.modelReg.put(testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT))
	f.modelReg.put(testModel(omJudge, mrtypes.ModelKind_MODEL_KIND_JUDGE))
	f.modelReg.put(testModel(omEmbed, mrtypes.ModelKind_MODEL_KIND_EMBEDDING))
	rjJudge(f, rjJudge2, 5)
	job := rjJob(t, f, "jR5")
	job.ModelId, job.JudgeModelId, job.EmbedModelId = omText, omJudge, omEmbed
	require.NoError(t, gvSetJob(f, f.ctx, "jR5", job))
	sp, spOps := rjSpares(t, f, "jR5", 5, nil, rjJudge2)
	dispAcc, err := f.addressCodec.StringToBytes(disp)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(dispAcc), sdk.NewCoins())
	for i, id := range ids {
		require.NoError(t, s5SealJ(f, srv, 3, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
		require.NoError(t, s5RevealJ(f, srv, 12, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
	}
	jrRevoke(f, 13)
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(17), "jR5")))
	m0, err := f.keeper.Miner.Get(f.ctx, "pR")
	require.NoError(t, err)

	ctx := s5At(f, 17).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.keeper.EndBlock(ctx))
	require.Equal(t, []string{rjJudge2}, rjRejudges(ctx))
	after := rjJob(t, f, "jR5")
	require.Equal(t, rjJudge2, after.JudgeModelId)
	require.NotContains(t, after.State, "resolved")
	require.Equal(t, uint64(500), after.DisputeBond, "the bond stays in escrow for the new jury")
	require.ElementsMatch(t, sp, s5Seats(t, f, "jR5"), "an audit jury of the judge in force")
	_, rErr := f.keeper.AuditCommittee.Get(f.ctx, keeper.RedoAnchorKeyForTest("jR5"))
	require.ErrorIs(t, rErr, collections.ErrNotFound, "the redo jury of the revoked judge is gone")
	redoClock, err := f.keeper.VerdictRounds.Has(f.ctx, keeper.RedoAnchorKeyForTest("jR5"))
	require.NoError(t, err)
	require.False(t, redoClock)
	human, err := f.keeper.AuditCommittee.Get(f.ctx, "jR5__humandispute")
	require.NoError(t, err)
	require.Equal(t, disp, human, "the dispute keeps its origin")

	rjVote(t, f, srv, "jR5", sp, spOps, []types.VerdictVote{vInv, vInv, vInv, vInv, vInv}, 18, 28, 10)
	_, err = srv.AdjudicateDispute(s5At(f, 29), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
	require.NoError(t, err, "every seal opened: the adjudication concludes")
	require.Contains(t, s5State(t, f, "jR5"), "+resolved+adjudicated")
	m1, err := f.keeper.Miner.Get(f.ctx, "pR")
	require.NoError(t, err)
	require.Less(t, m1.Stake, m0.Stake, "the primary is slashed")
	require.Positive(t, e14Udndr(f, sdk.AccAddress([]byte("client_s5_redo______"))), "the client is refunded")
	require.Equal(t, int64(1000), e14Udndr(f, sdk.AccAddress(dispAcc)), "the bond back with its reward")
}

// No decentralized seed at the deadline: no jury is drawn on a seed the proposer could choose, and the audit is not
// closed either, which would let a proposer that withholds the seed pay the primary; the deadline moves by the
// deferral stride, the votes of the revoked judge still decide nothing, and past audit_unwind_blocks the trade is
// undone as the lottery's bound undoes it, the client refunded and the primary neither paid nor slashed (C1 of the
// money review of R222; g8_rel222_test.go).
func TestG8S12_WithoutADecentralizedSeedTheRejudgeWaits(t *testing.T) {
	f, srv, ids, ops, _, _ := rjWorld(t, "jS", 5)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.CommitteeSeedSource = 1
	p.AuditUnwindBlocks = 30
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	before := jrRead(t, f, "jS")
	rjVote(t, f, srv, "jS", ids, ops, jrConvict, 2, 13, 0)
	jrRevoke(f, 14)
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	job := rjJob(t, f, "jS")
	require.NotContains(t, job.State, "resolved", "neither closed nor tallied")
	require.Equal(t, omJudge, job.JudgeModelId)
	require.Equal(t, before, jrRead(t, f, "jS"), "the votes of the revoked judge convict nobody")
	moved, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(36), "jS"))
	require.NoError(t, err)
	require.True(t, moved, "the deadline moves by the deferral stride")
	require.NoError(t, f.keeper.EndBlock(s5At(f, 36)))
	rel222Undone(t, f, "jS", before)
}
