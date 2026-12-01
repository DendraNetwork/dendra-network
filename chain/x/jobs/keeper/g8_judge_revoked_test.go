package keeper_test

import (
	"errors"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/header"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	mrtypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// G8, follow-up s1: a revoked judge decides no audit. While the registry is enforced, the seals and the
// reveals of a judge model governance revoked are refused, and an audit whose frozen judge is revoked
// closes as if the job had never been drawn: no slash, no clawback, the held pay released to the
// primary, the client refunded no further than the normal settlement, no judge seat paid, no missed draw
// billed. The benches drive the shipped handlers and the shipped EndBlocker over the worlds of the money
// review: a sealed jury of five (anchored at 1, commit phase to 11, reveal phase 12 to 16, deadline 16)
// or a jury in the open of five (deadline 6), a primary staked 1 000 000, and 70 000 of its pay held for
// a client at zero.

const jrClient = "client_adr059_______" // the client of a59Audit, at a zero balance

type jrMoney struct {
	stake  uint64 // the primary's stake
	payee  int64  // the primary's payee (its operator), udndr
	client int64  // the client, udndr
}

func jrRead(t *testing.T, f *fixture, jobId string) jrMoney {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, "p59-"+jobId)
	require.NoError(t, err)
	return jrMoney{
		stake:  m.Stake,
		payee:  e14Udndr(f, g8Acc(t, f, ssAddr20(t, f, "a59-op-p59-"+jobId))),
		client: e14Udndr(f, sdk.AccAddress([]byte(jrClient))),
	}
}

// jrArm registers the text model, the judge and the embedder, freezes job `jobId` on them, arms the
// registry when `armed`, pays the judges by weight, and revokes the judge when `revoked`.
func jrArm(t *testing.T, f *fixture, jobId string, armed, revoked bool) {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.EnforceModelRegistry = armed
	p.JudgePayMode = types.JudgePayMode_JUDGE_PAY_MODE_WEIGHTED
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	f.modelReg.put(testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT))
	f.modelReg.put(testModel(omJudge, mrtypes.ModelKind_MODEL_KIND_JUDGE))
	f.modelReg.put(testModel(omEmbed, mrtypes.ModelKind_MODEL_KIND_EMBEDDING))
	if revoked {
		jrRevoke(f, 1)
	}
	job, err := f.keeper.Job.Get(f.ctx, jobId)
	require.NoError(t, err)
	job.ModelId, job.JudgeModelId, job.EmbedModelId = omText, omJudge, omEmbed
	require.NoError(t, gvSetJob(f, f.ctx, jobId, job))
}

// jrRevoke records the revocation of the judge, as MsgRevokeModel does at height `h`.
func jrRevoke(f *fixture, h int64) {
	m := f.modelReg.models[omJudge]
	m.RevokedHeight = h
	f.modelReg.put(m)
}

func jrUnits(t *testing.T, f *fixture, mid string) uint64 {
	t.Helper()
	n, err := f.keeper.JudgeSeatUnits.Get(f.ctx, mid)
	if errors.Is(err, collections.ErrNotFound) {
		return 0
	}
	require.NoError(t, err)
	return n
}

// jrNeverAudited is the outcome of the rule, read in money first: the stake untouched, the client given
// nothing back, the 70 000 held paid to the primary, the retention gone, and the state that names why.
func jrNeverAudited(t *testing.T, f *fixture, jobId string, before jrMoney) {
	t.Helper()
	after := jrRead(t, f, jobId)
	t.Logf("%s: state=%q stake %d -> %d, payee %d -> %d, client %d -> %d", jobId, s5State(t, f, jobId),
		before.stake, after.stake, before.payee, after.payee, before.client, after.client)
	require.Equal(t, before.stake, after.stake, "no slash: a revoked judge convicts nobody")
	require.Equal(t, before.client, after.client, "the client is not refunded: the trade stands, as for a job never drawn")
	require.Equal(t, before.payee+70000, after.payee, "the held pay is released to the primary, as for a job never drawn")
	_, hErr := f.keeper.HeldFee.Get(f.ctx, jobId)
	require.ErrorIs(t, hErr, collections.ErrNotFound, "the retention is consumed")
	st := s5State(t, f, jobId)
	require.Contains(t, st, "+resolved+judgerevoked")
	require.NotContains(t, st, "clawed")
	require.NotContains(t, st, "unwound")
	_, aErr := f.keeper.AuditCommittee.Get(f.ctx, jobId)
	require.ErrorIs(t, aErr, collections.ErrNotFound, "the jury is purged")
	sealed, rErr := f.keeper.VerdictRounds.Has(f.ctx, jobId)
	require.NoError(t, rErr)
	require.False(t, sealed, "and its clock with it")
}

func jrSealed(t *testing.T, jobId string, armed, revoked bool) (*fixture, types.MsgServer, []string, []string) {
	t.Helper()
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, jobId, 5)
	jrArm(t, f, jobId, armed, revoked)
	return f, srv, ids, ops
}

// jrConvict is the vote of the money review's RA4: four invalid and one abstention, a conviction at the
// bar of four when the jury counts.
var jrConvict = []types.VerdictVote{vInv, vInv, vInv, vInv, vAbs}

// A2: the judge is revoked before the jury votes. Its seals are refused, nothing is revealed, and at the
// end of the reveal phase the audit closes as never audited. Before the fix the five seals and the five
// reveals were accepted and the jury clawed back 80 % of the primary's stake.
func TestG8S1_ARevokedJudgeNeitherSealsNorDecidesASealedAudit(t *testing.T) {
	f, srv, ids, ops := jrSealed(t, "jS", true, true)
	before := jrRead(t, f, "jS")
	sealErrs := make([]error, len(ids))
	for i, id := range ids {
		sealErrs[i] = s5Seal(f, srv, 2, "jS", id, ops[i], jrConvict[i], s5Salt(i))
	}
	for i, id := range ids {
		_ = s5Reveal(f, srv, 13, "jS", id, ops[i], jrConvict[i], s5Salt(i))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))

	jrNeverAudited(t, f, "jS", before)
	for _, id := range ids {
		require.Zero(t, jrUnits(t, f, id), "no judge seat is paid for this audit")
		require.Zero(t, a59Missed(t, f, id), "a judge the chain refuses is not billed a missed draw")
	}
	for i := range ids {
		require.ErrorIs(t, sealErrs[i], sdkerrors.ErrUnauthorized, "the seal of a revoked judge is refused")
		require.ErrorContains(t, sealErrs[i], "revoked")
	}
}

// A2, the votes cast while the judge was in force: they decide nothing once it is revoked, whatever was
// cast. A reveal after the revocation is refused; seals and reveals all made before it are not read.
func TestG8S1_VotesCastBeforeTheRevocationDecideNothingAfterIt(t *testing.T) {
	t.Run("revoked between the seal and the reveal", func(t *testing.T) {
		f, srv, ids, ops := jrSealed(t, "jB", true, false)
		before := jrRead(t, f, "jB")
		for i, id := range ids {
			require.NoError(t, s5Seal(f, srv, 2, "jB", id, ops[i], jrConvict[i], s5Salt(i)), "premise: the judge is in force")
		}
		jrRevoke(f, 12)
		revealErrs := make([]error, len(ids))
		for i, id := range ids {
			revealErrs[i] = s5Reveal(f, srv, 13, "jB", id, ops[i], jrConvict[i], s5Salt(i))
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))

		jrNeverAudited(t, f, "jB", before)
		for _, id := range ids {
			require.Zero(t, jrUnits(t, f, id), "a reveal refused earns no judge pay")
		}
		for i := range ids {
			require.ErrorIs(t, revealErrs[i], sdkerrors.ErrUnauthorized, "the reveal of a revoked judge is refused")
			require.ErrorContains(t, revealErrs[i], "revoked")
		}
	})
	t.Run("revoked after every reveal", func(t *testing.T) {
		f, srv, ids, ops := jrSealed(t, "jA", true, false)
		before := jrRead(t, f, "jA")
		for i, id := range ids {
			require.NoError(t, s5Seal(f, srv, 2, "jA", id, ops[i], jrConvict[i], s5Salt(i)))
		}
		for i, id := range ids {
			require.NoError(t, s5Reveal(f, srv, 13, "jA", id, ops[i], jrConvict[i], s5Salt(i)))
		}
		jrRevoke(f, 14)
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))

		jrNeverAudited(t, f, "jA", before)
		// Known limit, not a rule: a unit is counted at the reveal (judge_pay.go::noteJudgeSeat), and units
		// are per judge, not per audit, so the ones counted while the judge was in force stay.
		t.Logf("jA: judge pay units counted before the revocation: %d", jrUnits(t, f, ids[0]))
	})
}

// A3: the judge is revoked and its jury votes in the open. Its verdicts were already refused; the audit
// then waited for audit_unwind_blocks and was unwound, the client refunded the whole retention and the
// primary paid nothing. It now closes at its first deadline as never audited.
func TestG8S1_ARevokedJudgeInTheOpenClosesTheAuditAsNeverAudited(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := a59Audit(t, f, "jO", 5, 6)
	jrArm(t, f, "jO", true, true)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.AuditUnwindBlocks = 17280 // the mainnet value
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	before := jrRead(t, f, "jO")
	for i, id := range ids {
		_, err := srv.CreateCommit(f.ctx, &types.MsgCreateCommit{Creator: ops[i], JobId: "jO__verdict__" + id,
			ResultCommit: "0", ModelId: omJudge, WeightsHash: testModelSha(omJudge), ConfigHash: testConfigHash(omJudge)})
		require.ErrorContains(t, err, "revoked", "premise: in the open a revoked judge's verdict is refused")
	}
	require.NoError(t, f.keeper.EndBlock(aeCtx6(f)))
	atDeadline := s5State(t, f, "jO")
	h := int64(17290)
	require.NoError(t, f.keeper.EndBlock(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h).
		WithHeaderInfo(header.Info{Height: h, AppHash: []byte("ah-jO")})))

	jrNeverAudited(t, f, "jO", before)
	require.Contains(t, atDeadline, "+resolved+judgerevoked", "closed at its first deadline, not unwound a day later")
	for _, id := range ids {
		require.Zero(t, a59Missed(t, f, id))
	}
}

// Twin: a judge in force decides its audit as before, sealed or in the open, slash and clawback included.
func TestG8S1_AJudgeInForceStillDecidesItsAudit(t *testing.T) {
	t.Run("sealed", func(t *testing.T) {
		f, srv, ids, ops := jrSealed(t, "jF", true, false)
		before := jrRead(t, f, "jF")
		for i, id := range ids {
			require.NoError(t, s5Seal(f, srv, 2, "jF", id, ops[i], jrConvict[i], s5Salt(i)))
		}
		for i, id := range ids {
			require.NoError(t, s5Reveal(f, srv, 13, "jF", id, ops[i], jrConvict[i], s5Salt(i)))
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		after := jrRead(t, f, "jF")
		require.Contains(t, s5State(t, f, "jF"), "+resolved+clawed+quorum")
		require.Equal(t, uint64(200_000), after.stake, "80 % of the stake (slash_leak_bps at its default)")
		require.Greater(t, after.client, before.client, "the client is refunded")
		require.Equal(t, before.payee, after.payee, "a convicted primary is not paid")
		for i, id := range ids {
			want := uint64(1)
			if jrConvict[i] == vAbs {
				want = 0
			}
			require.Equal(t, want, jrUnits(t, f, id), "a judgement revealed in time is a paid seat")
		}
	})
	t.Run("in the open", func(t *testing.T) {
		f := initFixture(t)
		ids, _ := a59Audit(t, f, "jG", 5, 6)
		jrArm(t, f, "jG", true, false)
		before := jrRead(t, f, "jG")
		for _, id := range ids[:4] {
			aeVerdict(f, t, "jG", id, "0")
		}
		require.NoError(t, f.keeper.EndBlock(aeCtx6(f)))
		after := jrRead(t, f, "jG")
		require.Contains(t, s5State(t, f, "jG"), "+resolved+clawed+quorum")
		require.Less(t, after.stake, before.stake)
		require.Greater(t, after.client, before.client)
	})
}

// Twin: with the registry not enforced nothing changes, even for a judge the registry records as revoked.
func TestG8S1_ADisarmedRegistryLeavesTheAuditToItsJury(t *testing.T) {
	t.Run("sealed", func(t *testing.T) {
		f, srv, ids, ops := jrSealed(t, "jD", false, true)
		for i, id := range ids {
			require.NoError(t, s5Seal(f, srv, 2, "jD", id, ops[i], jrConvict[i], s5Salt(i)), "no registry, no refusal")
		}
		for i, id := range ids {
			require.NoError(t, s5Reveal(f, srv, 13, "jD", id, ops[i], jrConvict[i], s5Salt(i)))
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		require.Contains(t, s5State(t, f, "jD"), "+resolved+clawed+quorum")
		require.Equal(t, uint64(200_000), jrRead(t, f, "jD").stake)
	})
	t.Run("in the open", func(t *testing.T) {
		f := initFixture(t)
		ids, _ := a59Audit(t, f, "jE", 5, 6)
		jrArm(t, f, "jE", false, true)
		for _, id := range ids[:4] {
			aeVerdict(f, t, "jE", id, "0")
		}
		require.NoError(t, f.keeper.EndBlock(aeCtx6(f)))
		require.Contains(t, s5State(t, f, "jE"), "+resolved+clawed+quorum")
	})
}

// Twin: a revocation after the audit concluded changes nothing, neither the state nor a coin.
func TestG8S1_ARevocationAfterTheResolutionChangesNothing(t *testing.T) {
	for _, c := range []struct {
		name  string
		vote  types.VerdictVote
		state string
	}{{"clawed", vInv, "+resolved+clawed+quorum"}, {"vindicated", vVal, "+resolved+vindicated+quorum"}} {
		t.Run(c.name, func(t *testing.T) {
			f, srv, ids, ops := jrSealed(t, "jR", true, false)
			for i, id := range ids {
				require.NoError(t, s5Seal(f, srv, 2, "jR", id, ops[i], c.vote, s5Salt(i)))
			}
			for i, id := range ids {
				require.NoError(t, s5Reveal(f, srv, 13, "jR", id, ops[i], c.vote, s5Salt(i)))
			}
			require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
			resolved, money := s5State(t, f, "jR"), jrRead(t, f, "jR")
			require.Contains(t, resolved, c.state)
			jrRevoke(f, 17)
			for _, h := range []int64{17, 256, 17296} {
				require.NoError(t, f.keeper.EndBlock(s5At(f, h)))
			}
			_, err := srv.AdjudicateDispute(s5At(f, 17297), &types.MsgAdjudicateDispute{Creator: ops[0], JobId: "jR"})
			require.ErrorContains(t, err, "already resolved")
			require.Equal(t, resolved, s5State(t, f, "jR"))
			require.Equal(t, money, jrRead(t, f, "jR"))
		})
	}
	// Adjudicated by a transaction before its deadline, then the judge is revoked: the deadline still due
	// finds a resolved job and closes nothing.
	t.Run("adjudicated before its deadline", func(t *testing.T) {
		f, srv, ids, ops := jrSealed(t, "jQ", true, false)
		for i, id := range ids {
			require.NoError(t, s5Seal(f, srv, 2, "jQ", id, ops[i], vInv, s5Salt(i)))
		}
		for i, id := range ids {
			require.NoError(t, s5Reveal(f, srv, 12, "jQ", id, ops[i], vInv, s5Salt(i)))
		}
		_, err := srv.AdjudicateDispute(s5At(f, 13), &types.MsgAdjudicateDispute{Creator: ops[0], JobId: "jQ"})
		require.NoError(t, err)
		resolved, money := s5State(t, f, "jQ"), jrRead(t, f, "jQ")
		require.Contains(t, resolved, "+resolved+adjudicated")
		due, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(16), "jQ"))
		require.NoError(t, err)
		require.True(t, due, "premise: the deadline is still booked")
		jrRevoke(f, 14)
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		require.Equal(t, resolved, s5State(t, f, "jQ"))
		require.Equal(t, money, jrRead(t, f, "jQ"))
	})
}

// The appeal deadline: below the bar at its first deadline, the audit waits for an appeal, and a late
// vote cast while the judge was in force would reach the bar. The judge is revoked before the appeal
// deadline, which closes the audit as never audited instead of letting that vote convict.
func TestG8S1_TheAppealDeadlineClosesTheAuditOfARevokedJudge(t *testing.T) {
	f := initFixture(t)
	ids, _ := a59Audit(t, f, "jL", 5, 6)
	jrArm(t, f, "jL", true, false)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.AppealWindow = 10
	p.AuditUnwindBlocks = 0
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	before := jrRead(t, f, "jL")
	for _, id := range ids[:3] {
		aeVerdict(f, t, "jL", id, "0")
	}
	require.NoError(t, f.keeper.EndBlock(aeCtx6(f)))
	appeal, err := f.keeper.PendingAppealResolve.Has(f.ctx, collections.Join(int64(16), "jL"))
	require.NoError(t, err)
	require.True(t, appeal, "premise: three of five is below the bar, the appeal is booked")
	aeVerdict(f, t, "jL", ids[3], "0") // the fourth vote, cast while the judge was in force
	jrRevoke(f, 7)
	h := int64(16)
	require.NoError(t, f.keeper.EndBlock(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h).
		WithHeaderInfo(header.Info{Height: h, AppHash: []byte("ah-jL")})))
	jrNeverAudited(t, f, "jL", before)
}

// A dispute bond escrowed on such an audit is returned: no instance remains to hear it, and no committee
// found the disputer wrong.
func TestG8S1_ADisputeBondIsReturnedWhenTheJudgeIsRevoked(t *testing.T) {
	f, _, _, _ := jrSealed(t, "jH", true, true)
	dispAcc := sdk.AccAddress([]byte("disputer_g8s1_______"))
	disp, err := f.addressCodec.BytesToString(dispAcc)
	require.NoError(t, err)
	f.bank.setBalance(dispAcc, sdk.NewCoins())
	job, err := f.keeper.Job.Get(f.ctx, "jH")
	require.NoError(t, err)
	job.Disputer, job.DisputeBond = disp, 30_000_000 // the mainnet dispute_bond
	require.NoError(t, gvSetJob(f, f.ctx, "jH", job))
	treasury := e14Pools(f).Treasury
	before := jrRead(t, f, "jH")
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	jrNeverAudited(t, f, "jH", before)
	require.Equal(t, int64(30_000_000), e14Udndr(f, dispAcc), "the bond goes back to the disputer")
	job, err = f.keeper.Job.Get(f.ctx, "jH")
	require.NoError(t, err)
	require.Zero(t, job.DisputeBond, "consumed")
	require.Equal(t, treasury, e14Pools(f).Treasury, "nothing is confiscated")
}

// A redundant job's dispute is decided on the work model's re-commits, not by the judge: its deadline
// resolves it as before, innocence by default, whatever happened to the judge.
func TestG8S1_ARedundantJobsDisputeIsLeftAsItIs(t *testing.T) {
	f := initFixture(t)
	a59Audit(t, f, "jM", 5, 6)
	jrArm(t, f, "jM", true, true)
	job, err := f.keeper.Job.Get(f.ctx, "jM")
	require.NoError(t, err)
	job.State = "open+paid+disputed"
	require.NoError(t, gvSetJob(f, f.ctx, "jM", job))
	before := jrRead(t, f, "jM")
	require.NoError(t, f.keeper.EndBlock(aeCtx6(f)))
	require.Equal(t, "open+paid+disputed+resolved", s5State(t, f, "jM"))
	require.Equal(t, before, jrRead(t, f, "jM"), "no release: a redundant job holds no optimistic retention")
}

// A judge record the registry cannot give back is no revocation: closing as never audited pays a held
// fee with no audit, which an unknown state never licenses. The jury decides as before.
func TestG8S1_AJudgeTheRegistryCannotReadIsNotTakenForRevoked(t *testing.T) {
	f, srv, ids, ops := jrSealed(t, "jN", true, false)
	delete(f.modelReg.models, omJudge)
	for i, id := range ids {
		require.NoError(t, s5Seal(f, srv, 2, "jN", id, ops[i], jrConvict[i], s5Salt(i)))
	}
	for i, id := range ids {
		require.NoError(t, s5Reveal(f, srv, 13, "jN", id, ops[i], jrConvict[i], s5Salt(i)))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	require.Contains(t, s5State(t, f, "jN"), "+resolved+clawed+quorum")
}

// A seal on a job whose judge cannot be checked is refused while the registry is enforced (fail closed);
// with the registry off nothing is read.
func TestG8S1_ASealOnAnUnreadableJobIsRefusedWhileTheRegistryIsEnforced(t *testing.T) {
	for _, armed := range []bool{true, false} {
		f, srv, ids, ops := jrSealed(t, "jX", armed, false)
		require.NoError(t, f.keeper.Job.Remove(f.ctx, "jX"))
		err := s5Seal(f, srv, 2, "jX", ids[0], ops[0], vInv, s5Salt(0))
		if !armed {
			require.NoError(t, err, "registry off: the seal is checked as before")
			continue
		}
		require.ErrorIs(t, err, sdkerrors.ErrLogic)
		require.ErrorContains(t, err, "job unreadable")
	}
}

// The transaction path: every seal of a sealed jury is opened, so a permissionless adjudication could
// conclude at once. With the judge revoked after the votes it is refused, and the deadline closes the
// audit as never audited. Twins: the judge in force, or the registry off, the adjudication convicts.
func TestG8S1_NoTransactionAdjudicatesTheAuditOfARevokedJudge(t *testing.T) {
	setup := func(t *testing.T, armed bool) (*fixture, types.MsgServer, []string) {
		f, srv, ids, ops := jrSealed(t, "jT", armed, false)
		for i, id := range ids {
			require.NoError(t, s5Seal(f, srv, 2, "jT", id, ops[i], vInv, s5Salt(i)))
		}
		for i, id := range ids {
			require.NoError(t, s5Reveal(f, srv, 12, "jT", id, ops[i], vInv, s5Salt(i)))
		}
		return f, srv, ops
	}
	adjudicate := func(f *fixture, srv types.MsgServer, op string) error {
		_, err := srv.AdjudicateDispute(s5At(f, 13), &types.MsgAdjudicateDispute{Creator: op, JobId: "jT"})
		return err
	}
	t.Run("judge in force", func(t *testing.T) {
		f, srv, ops := setup(t, true)
		require.NoError(t, adjudicate(f, srv, ops[0]), "every seal opened after the commit phase: final")
		require.Contains(t, s5State(t, f, "jT"), "+resolved+adjudicated")
		require.Equal(t, uint64(200_000), jrRead(t, f, "jT").stake)
	})
	t.Run("registry off, judge revoked", func(t *testing.T) {
		f, srv, ops := setup(t, false)
		jrRevoke(f, 13)
		require.NoError(t, adjudicate(f, srv, ops[0]), "with the registry off a revocation changes nothing")
		require.Contains(t, s5State(t, f, "jT"), "+resolved+adjudicated")
		require.Equal(t, uint64(200_000), jrRead(t, f, "jT").stake)
	})
	t.Run("judge revoked after the votes", func(t *testing.T) {
		f, srv, ops := setup(t, true)
		before := jrRead(t, f, "jT")
		jrRevoke(f, 13)
		err := adjudicate(f, srv, ops[0])
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
		require.ErrorContains(t, err, "revoked")
		require.NotContains(t, s5State(t, f, "jT"), "resolved")
		require.Equal(t, before, jrRead(t, f, "jT"), "a refused adjudication moves nothing")
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		jrNeverAudited(t, f, "jT", before)
	})
}

// The end of the commit phase: a jury whose judge is revoked cannot seal, and its seats are neither
// billed nor replaced (a replacement could not seal either). Twins: the judge in force, or the registry
// off, the mute seats of the same jury are billed and replaced.
func TestG8S1_ARevokedJudgesJuryIsNeitherBilledNorReplaced(t *testing.T) {
	open := func(t *testing.T, armed, revoked bool) (*fixture, []string) {
		f := initFixture(t)
		ids, _, _ := s5Rounds(t, f, "jP", 5, 4, 2)
		jrArm(t, f, "jP", armed, revoked)
		serveAllMiners(t, f, omText, omJudge, omEmbed) // the spares may sit on this judge's jury
		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
		return f, ids
	}
	for _, c := range []struct {
		name           string
		armed, revoked bool
	}{{"judge in force", true, false}, {"registry off, judge revoked", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			f, ids := open(t, c.armed, c.revoked)
			r, err := f.keeper.VerdictRounds.Get(f.ctx, "jP")
			require.NoError(t, err)
			require.Equal(t, uint64(2), r.Round, "below the bar, the jury opens a replacement round")
			billed := uint64(0)
			for _, id := range ids {
				billed += a59Missed(t, f, id)
			}
			require.Positive(t, billed, "the replaced mute seats are billed")
		})
	}
	t.Run("judge revoked", func(t *testing.T) {
		f, ids := open(t, true, true)
		before := jrRead(t, f, "jP")
		r, err := f.keeper.VerdictRounds.Get(f.ctx, "jP")
		require.NoError(t, err)
		require.Equal(t, uint64(1), r.Round, "no replacement round")
		require.Equal(t, ids, s5Seats(t, f, "jP"), "no seat leaves")
		for _, id := range ids {
			require.Zero(t, a59Missed(t, f, id), "no seat is billed")
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		jrNeverAudited(t, f, "jP", before)
		for _, id := range ids {
			require.Zero(t, a59Missed(t, f, id), "nor at the closure")
		}
	})
}

// The deferral paths: a job selected for audit whose jury stays below the floor is unwound once its debt
// reaches audit_unwind_blocks. With its judge revoked it can never be judged, so the unwind releases the
// held pay instead of refunding it. Twins: the judge in force, or the registry off, the unwind refunds
// the client as before.
func TestG8S1_AnUnwindOfARevokedJudgesJobReleasesInsteadOfRefunding(t *testing.T) {
	for _, c := range []struct {
		name           string
		armed, revoked bool
	}{{"judge in force", true, false}, {"registry off, judge revoked", false, true}, {"judge revoked", true, true}} {
		name, revoked := c.name, c.armed && c.revoked
		t.Run(name, func(t *testing.T) {
			f := initFixture(t)
			p := d8Params(t, 500)
			p.EnforceModelRegistry = c.armed
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			f.modelReg.put(testModel(omText, mrtypes.ModelKind_MODEL_KIND_TEXT))
			f.modelReg.put(testModel(omJudge, mrtypes.ModelKind_MODEL_KIND_JUDGE))
			f.modelReg.put(testModel(omEmbed, mrtypes.ModelKind_MODEL_KIND_EMBEDDING))
			if c.revoked {
				jrRevoke(f, 1)
			}
			aeFundModule(f)
			clientAcc, client := d8Account(t, f, "client_g8s1_floor___")
			opAcc, op := d8Account(t, f, "operator_g8s1_floor_")
			// The primary is the only miner, so the draw seats nobody: a jury below the floor.
			require.NoError(t, gvSetMiner(f, f.ctx, "mFloor", types.Miner{MinerId: "mFloor", Operator: op, Stake: aeStake}))
			require.NoError(t, gvSetJob(f, f.ctx, "jFloor", types.Job{
				JobId: "jFloor", State: "open+paid+optimistic", MinerId: "mFloor", Client: client, Fee: 100000,
				ModelId: omText, JudgeModelId: omJudge, EmbedModelId: omEmbed,
			}))
			require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jFloor", 80000))
			require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "jFloor", 1))
			require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(d8H, "jFloor")))

			require.NoError(t, f.keeper.EndBlock(d8Ctx(f, d8H)))

			job, err := f.keeper.Job.Get(f.ctx, "jFloor")
			require.NoError(t, err)
			m, err := f.keeper.Miner.Get(f.ctx, "mFloor")
			require.NoError(t, err)
			t.Logf("%s: state=%q client=%d operator=%d stake=%d", name, job.State, e14Udndr(f, clientAcc), e14Udndr(f, opAcc), m.Stake)
			require.Equal(t, aeStake, m.Stake, "never slashed for a missing jury")
			_, hErr := f.keeper.HeldFee.Get(f.ctx, "jFloor")
			require.ErrorIs(t, hErr, collections.ErrNotFound, "past the bound the retention is consumed")
			require.Empty(t, e14PendingAuditOf(t, f, "jFloor"), "settled, not postponed")
			selected, sErr := f.keeper.AuditSelected.Has(f.ctx, "jFloor")
			require.NoError(t, sErr)
			require.False(t, selected, "the selection marker leaves with the debt")
			if !revoked {
				require.Contains(t, job.State, "+resolved+unwound")
				require.Equal(t, int64(80000), e14Udndr(f, clientAcc), "the client gets the retention back")
				require.Equal(t, int64(0), e14Udndr(f, opAcc))
				return
			}
			require.Contains(t, job.State, "+resolved+judgerevoked")
			require.NotContains(t, job.State, "unwound")
			require.Equal(t, int64(0), e14Udndr(f, clientAcc), "the trade stands: the client is not refunded")
			require.Equal(t, int64(80000), e14Udndr(f, opAcc), "the held pay goes to the primary")
		})
	}
}
