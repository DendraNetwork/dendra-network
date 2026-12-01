package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, follow-up s1, R1 of the review of F1: the settlement mode does not change by a vote.
//
// A dozen settlement paths read the mode in force, not the mode a job was opened under. With a job open,
// a vote from the redundant to the optimistic settlement let an answer given after the judge's revocation
// (accepted, since the redundant settlement checks no judge) be paid by settleOptimistic, and its audit
// then closed as never audited: paid unchecked. MsgUpdateParams now refuses any change of
// verification_mode; the mode changes only with an upgrade, whose migration handles the open jobs, and the
// mainnet starts in mode 1 in its genesis.

const r1Refusal = "verification_mode does not change by vote"

// r1Vote is the parameter set a vote would write: the current one, with the fields of the public network's
// optimistic set (reveal_delay_governance_test.go::livePublicParams, with the reveal delay the chain
// serves) and the mode `mode`.
func r1Vote(t *testing.T, f *fixture, ctx sdk.Context, mode uint64) types.Params {
	t.Helper()
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	live := livePublicParams()
	p.AuditSampleBps, p.MinStake, p.SlashLeakBps, p.FeeBurnBps = live.AuditSampleBps, live.MinStake, live.SlashLeakBps, live.FeeBurnBps
	p.DisputeWindow, p.DisputeBond, p.AuditResolveTimeout, p.HoldBps = live.DisputeWindow, live.DisputeBond, live.AuditResolveTimeout, live.HoldBps
	p.AuditMinQuorum, p.SilenceSlashBps, p.CommitteeSeedSource = live.AuditMinQuorum, live.SilenceSlashBps, live.CommitteeSeedSource
	p.CommitteeMinVrfContributors, p.AvailRequireDemand, p.CommitteeRevealDelay = live.CommitteeMinVrfContributors, live.AvailRequireDemand, 1
	p.VerificationMode = mode
	// The registry of g8Fixture is armed, and an armed registry requires sealed verdicts (G8 s13,
	// types/params_judges.go::validateJudges): the voted set seals its juries, as the mainnet table does.
	return s13Sealed(p, true)
}

func r1Update(f *fixture, srv types.MsgServer, ctx sdk.Context, p types.Params) error {
	_, err := srv.UpdateParams(ctx, &types.MsgUpdateParams{Authority: f.authority, Params: p})
	return err
}

func r1Mode(t *testing.T, f *fixture, ctx sdk.Context) uint64 {
	t.Helper()
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	return p.VerificationMode
}

// The witness: a vote that keeps the optimistic mode passes. The sets the benches below vote are valid
// ones: their refusal is the mode's, nothing else. Since G160 a vote that keeps the redundant mode is refused
// too, by Validate (types/params.go), on a chain a bench left in that mode with Params.Set.
func TestG8S1R1_AVoteThatKeepsTheModePasses(t *testing.T) {
	for _, mode := range []uint64{0, 1} {
		f, ctx, srv, _, _ := g8Fixture(t)
		p := r1Vote(t, f, ctx, mode)
		require.NoError(t, f.keeper.Params.Set(ctx, p))
		p.AuditSampleBps = 6000
		err := r1Update(f, srv, ctx, p)
		after, gErr := f.keeper.Params.Get(ctx)
		require.NoError(t, gErr)
		require.Equal(t, mode, after.VerificationMode)
		if mode == 0 {
			require.ErrorContains(t, err, "verification_mode=0 is refused", "mode 0 kept")
			require.NotEqual(t, uint64(6000), after.AuditSampleBps, "the refused vote writes nothing")
			continue
		}
		require.NoError(t, err, "mode %d kept", mode)
		require.Equal(t, uint64(6000), after.AuditSampleBps, "the vote is applied")
	}
}

// A vote may not switch the mode, in either direction: refused, the parameters unchanged. From the
// optimistic mode the set in the redundant mode is refused first by Validate (since G160), before the check
// of the mode in force; either refusal leaves the mode as it was.
func TestG8S1R1_AVoteMayNotChangeTheMode(t *testing.T) {
	for _, from := range []uint64{0, 1} {
		f, ctx, srv, _, _ := g8Fixture(t)
		require.NoError(t, f.keeper.Params.Set(ctx, r1Vote(t, f, ctx, from)))
		err := r1Update(f, srv, ctx, r1Vote(t, f, ctx, 1-from))
		want := r1Refusal
		if from == 1 {
			want = "verification_mode=0 is refused"
		}
		require.ErrorContains(t, err, want, "from mode %d", from)
		require.Equal(t, from, r1Mode(t, f, ctx), "the mode in force is unchanged")
	}
}

// Fail-closed: while the parameters in force cannot be read, the mode in force is unknown and no vote is
// written; once they can, the same vote passes. The vote carries a set Validate accepts (the optimistic
// one), so its refusal is the read's.
func TestG8S1R1_AVoteIsRefusedWhileTheModeInForceIsUnreadable(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	vote := keeper.OptimisticOverlay(keeper.RedundantTestParams())
	require.NoError(t, f.keeper.Params.Remove(f.ctx))
	err := r1Update(f, srv, sdk.UnwrapSDKContext(f.ctx), vote)
	require.ErrorContains(t, err, "params unreadable")
	_, gErr := f.keeper.Params.Get(f.ctx)
	require.Error(t, gErr, "nothing is written")
	require.NoError(t, f.keeper.Params.Set(f.ctx, vote))
	require.NoError(t, r1Update(f, srv, sdk.UnwrapSDKContext(f.ctx), vote), "witness: readable, the same vote passes")
}

// R1 end to end. The job opens at 10 under the redundant settlement with the registry armed; the judge
// alone is revoked at 12; the primary answers at 13, accepted (the redundant settlement checks no judge).
// A vote then tries to switch the network to the optimistic settlement while the job is open. Before the
// fix the vote passed, SettleSemantic paid the primary on settleOptimistic, and the audit closed as never
// audited: the primary's operator +400, the client 0. Now the vote is refused and nothing is paid.
func TestG8S1R1_AModeSwitchCannotPayAnAnswerGivenAfterTheRevocation(t *testing.T) {
	f, ctx, srv, client, ops := g8Fixture(t)
	require.Equal(t, uint64(0), r1Mode(t, f, ctx), "premise: the redundant settlement")
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "r1", Fee: 500, ModelId: omText})
	require.NoError(t, err)
	prim := g8Committee(t, f, ctx, "r1", ops)[0]
	opAcc := g8Acc(t, f, ops[prim])
	opBefore := f.bank.balOf(opAcc).AmountOf("udndr").Int64()
	g8Revoke(f, omJudge, 12)
	require.NoError(t, f1Answer(srv, ctx, 13, ops, "r1", prim), "the redundant settlement checks no judge")

	vote := r1Vote(t, f, ctx, 1)
	vote.AuditSampleBps = 10000 // every job drawn, as for a newcomer under probation
	err = r1Update(f, srv, ctx.WithBlockHeight(13), vote)
	require.ErrorContains(t, err, r1Refusal)
	require.Equal(t, uint64(0), r1Mode(t, f, ctx))

	_, _ = srv.SettleSemantic(ctx.WithBlockHeight(14), &types.MsgSettleSemantic{Creator: client, JobId: "r1"})
	_, hErr := f.keeper.HeldFee.Get(ctx, "r1")
	require.Error(t, hErr, "nothing is held: no optimistic settlement took place")
	f1Blocks(t, f, ctx, 15, 400)
	job, err := f.keeper.Job.Get(ctx, "r1")
	require.NoError(t, err)
	require.NotContains(t, job.State, "optimistic")
	require.NotContains(t, job.State, "judgerevoked")
	require.Equal(t, opBefore, f.bank.balOf(opAcc).AmountOf("udndr").Int64(), "the primary is not paid for an unchecked answer")
}

// The hardening of the review: a job frozen on a judge already revoked could, under F1, take no answer,
// and its escrow was held until the expiry. jobModelsAt now refuses such an opening, and no escrow is taken.
// No transaction reaches this: RevokeModel's authority is governance, which executes in the gov EndBlocker
// after every transaction of its block, and an opening in a later block reads an anchor where CurrentOfKind
// already skips the revoked judge. The bench writes the revocation before the opening of the same block,
// the order of the two cases the refusal defends against (job_models.go::msgServer.jobModelsAt): an opening
// governance itself executes after the revocation in the same EndBlocker, and a hand-written genesis whose
// judge carries a revocation height above the new chain's heights.
func TestG8S1R1_AJobCannotOpenOnAJudgeRevokedInItsBlock(t *testing.T) {
	f, ctx, srv, client, _ := g8Fixture(t)
	clientAcc := g8Acc(t, f, client)
	before := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	g8Revoke(f, omJudge, ctx.BlockHeight())
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "r1c", Fee: 500, ModelId: omText})
	require.ErrorContains(t, err, "judge")
	_, gErr := f.keeper.Job.Get(ctx, "r1c")
	require.Error(t, gErr, "no job is stored")
	require.Equal(t, before, f.bank.balOf(clientAcc).AmountOf("udndr").Int64(), "no escrow is taken")
}
