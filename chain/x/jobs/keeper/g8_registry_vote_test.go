package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, follow-up s1, C1 of the review of R1: the registry is not disarmed by a vote.
//
// The harm of R1 (an answer given after the judge's revocation, paid unchecked) was reachable without
// touching verification_mode, by two votes on enforce_model_registry: disarmed, CreateCommit no longer
// checks the models (job_models.go::commitModelAllowed) and the answer is accepted; re-armed, the audit
// of the revoked judge closes as never audited (audit_judge_revoked.go::closeUnjudged) and the held pay
// goes to the primary. MsgUpdateParams now refuses enforce_model_registry from true to false; the
// registry is disarmed only by an upgrade. Arming by vote stays allowed (the testnet's path,
// dendra_model_registry_proposals.sh): a job opened while the registry was off names no judge, so its
// audit never closes as never audited, and once armed its answers are refused (it ends by expiry).

const c1Refusal = "enforce_model_registry is not disarmed by vote"

// c1Base is a valid optimistic parameter set (as a migration would write it), every job drawn, with the
// registry armed or not.
func c1Base(t *testing.T, f *fixture, ctx sdk.Context, armed bool) types.Params {
	t.Helper()
	p := r1Vote(t, f, ctx, 1)
	p.AuditSampleBps = 10000
	p.AuditUnwindBlocks = 240
	p.EnforceModelRegistry = armed
	// The fallback seed, as the disposable benches use it: no validator contributes a VRF key here, so a
	// job opened under this set would otherwise never have its committee revealed.
	p.CommitteeSeedSource, p.CommitteeMinVrfContributors = 0, 0
	keeper.RequireValidButForTheMode(t, p)
	return p
}

// The reviewer's path, turned into the rule: mode 1 throughout, the registry armed, the judge alone revoked
// at 12, the primary's answer at 13 refused (F1). A vote to disarm the registry is refused, so the answer
// stays refused and nothing is paid. Before the fix the vote passed, the answer was accepted and settled
// (400 held), a second vote re-armed the registry, and the audit closed as never audited: the primary's
// operator +400, the client 0.
func TestG8S1C1_AVoteCannotDisarmTheRegistry(t *testing.T) {
	f, ctx, srv, client, ops, prim := f1World(t, "c1a")
	base := c1Base(t, f, ctx, true)
	require.NoError(t, f.keeper.Params.Set(ctx, base))
	opAcc := g8Acc(t, f, ops[prim])
	opBefore := f.bank.balOf(opAcc).AmountOf("udndr").Int64()
	g8Revoke(f, omJudge, 12)
	require.Error(t, f1Answer(srv, ctx, 13, ops, "c1a", prim), "premise: F1 refuses the answer while the registry is armed")

	off := base
	off.EnforceModelRegistry = false
	require.ErrorContains(t, r1Update(f, srv, ctx.WithBlockHeight(13), off), c1Refusal)
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	require.True(t, p.EnforceModelRegistry, "the registry stays armed")

	require.Error(t, f1Answer(srv, ctx, 13, ops, "c1a", prim), "the answer after the revocation stays refused")
	_, _ = srv.SettleSemantic(ctx.WithBlockHeight(14), &types.MsgSettleSemantic{Creator: client, JobId: "c1a"})
	_, hErr := f.keeper.HeldFee.Get(ctx, "c1a")
	require.Error(t, hErr, "nothing settled, nothing held")
	f1Blocks(t, f, ctx, 15, 700)
	job, err := f.keeper.Job.Get(ctx, "c1a")
	require.NoError(t, err)
	require.NotContains(t, job.State, "judgerevoked")
	require.Equal(t, opBefore, f.bank.balOf(opAcc).AmountOf("udndr").Int64(), "the primary is not paid for an answer given after the revocation")
}

// The witnesses: a vote that keeps the registry armed, or keeps it off, passes; a vote that arms it passes.
func TestG8S1C1_AVoteMayKeepOrArmTheRegistry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from, to bool
	}{{"armed kept", true, true}, {"off kept", false, false}, {"armed by vote", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, ctx, srv, _, _ := g8Fixture(t)
			require.NoError(t, f.keeper.Params.Set(ctx, c1Base(t, f, ctx, tc.from)))
			next := c1Base(t, f, ctx, tc.to)
			next.AuditSampleBps = 6000
			require.NoError(t, r1Update(f, srv, ctx, next))
			p, err := f.keeper.Params.Get(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.to, p.EnforceModelRegistry)
			require.Equal(t, uint64(6000), p.AuditSampleBps, "the vote is applied")
		})
	}
}

// Fail-closed: while the parameters in force cannot be read, whether the vote disarms the registry is
// unknown, and the vote is refused.
func TestG8S1C1_ADisarmingVoteIsRefusedWhileTheParamsAreUnreadable(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	require.NoError(t, f.keeper.Params.Remove(f.ctx))
	p := keeper.OptimisticOverlay(keeper.RedundantTestParams())
	p.EnforceModelRegistry = false
	require.ErrorContains(t, r1Update(f, srv, sdk.UnwrapSDKContext(f.ctx), p), "params unreadable")
}

// c1ArmOutcome runs a job opened while the registry is off, answered and settled at once, whose judge is
// revoked; then, when `arm`, a vote arms the registry. It returns the job's final state and what the
// primary's operator and the client gained after the settlement.
func c1ArmOutcome(t *testing.T, arm bool) (string, int64, int64) {
	t.Helper()
	f, ctx, srv, client, ops := g8Fixture(t)
	require.NoError(t, f.keeper.Params.Set(ctx, c1Base(t, f, ctx, false)))
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: "c1b", Fee: 500})
	require.NoError(t, err)
	job, err := f.keeper.Job.Get(ctx, "c1b")
	require.NoError(t, err)
	require.Empty(t, job.JudgeModelId, "premise: a job opened while the registry is off names no judge")
	f1Blocks(t, f, ctx, 10, 11) // the committee is revealed after the delay of the optimistic set
	prim := g8Committee(t, f, ctx, "c1b", ops)[0]
	require.NoError(t, f1Answer(srv, ctx, 12, ops, "c1b", prim))
	_, err = srv.SettleSemantic(ctx.WithBlockHeight(12), &types.MsgSettleSemantic{Creator: client, JobId: "c1b"})
	require.NoError(t, err)
	g8Revoke(f, omJudge, 12)
	opAcc, clientAcc := g8Acc(t, f, ops[prim]), g8Acc(t, f, client)
	opBefore := f.bank.balOf(opAcc).AmountOf("udndr").Int64()
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64()
	if arm {
		require.NoError(t, r1Update(f, srv, ctx.WithBlockHeight(13), c1Base(t, f, ctx, true)), "arming by vote passes")
	}
	f1Blocks(t, f, ctx, 14, 700)
	job, err = f.keeper.Job.Get(ctx, "c1b")
	require.NoError(t, err)
	return job.State, f.bank.balOf(opAcc).AmountOf("udndr").Int64() - opBefore, f.bank.balOf(clientAcc).AmountOf("udndr").Int64() - clientBefore
}

// Arming by vote pays nothing unaudited: the in-flight job ends exactly as it would without the vote, and
// its audit never closes as never audited.
func TestG8S1C1_ArmingByVotePaysNothingUnaudited(t *testing.T) {
	stateOff, opOff, clientOff := c1ArmOutcome(t, false)
	stateArmed, opArmed, clientArmed := c1ArmOutcome(t, true)
	t.Logf("off: %q op %+d client %+d; armed by vote: %q op %+d client %+d", stateOff, opOff, clientOff, stateArmed, opArmed, clientArmed)
	require.NotContains(t, stateArmed, "judgerevoked")
	require.Equal(t, stateOff, stateArmed)
	require.Equal(t, opOff, opArmed)
	require.Equal(t, clientOff, clientArmed)
}
