package keeper_test

import (
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, follow-up s6 (money, from before G8). Under the redundant settlement (verification_mode 0) a job is paid
// on a complete work committee (SettleSemantic, Payout). An incomplete committee on a model still in force was
// rescheduled by the expiry every jobExpiryRetryBlocks, for ever: a member that never answers held the client's
// escrow without bound, and with it the coverage (stake.go::openJobFees) and the exit
// (miner_vitality.go::hasOpenObligation, clause d) of the members that did answer. A FinalizeJob on two agreeing
// answers out of three (permissionless: a strict majority of the assigned committee) marked the job
// "+finalized", which took it out of the expiry for good: no appointment left, the escrow held, and no payout
// while the committee stays incomplete.
//
// The bound is the job's own expiry (job_expiry_blocks, policy_params.go::effectiveJobExpiry): the window a job
// has to be served. At its expiry an incomplete committee is refunded in full, like a job nobody served, and
// nothing pays or slashes on the job afterwards. Since G154 the redundant settlement settles nothing, so a complete
// committee is refunded at its expiry too (job_expiry.go::canStillSettle).

// s6Late is how many retries past the appointment the benches drive, 1 000 blocks apart
// (job_expiry.go::jobExpiryRetryBlocks): the escrow must be back at the appointment, not after some of them.
const s6Late = 10

const s6Returned = "escrow already returned"

// s6Visits drives the shipped EndBlocker at the appointment `due` and at s6Late retries after it.
func s6Visits(t *testing.T, f *fixture, ctx sdk.Context, due int64) {
	t.Helper()
	for i := int64(0); i <= s6Late; i++ {
		require.NoError(t, f.keeper.EndBlock(ctx.WithBlockHeight(due+i*1000)))
	}
}

// s6Job opens job `id` (fee 500) on the redundant settlement, the registry armed or not, and returns its
// committee and a commit builder for its model.
func s6Job(t *testing.T, armed bool, id string) (*fixture, sdk.Context, types.MsgServer, string, map[string]string, []string, func(mid, result string) *types.MsgCreateCommit) {
	t.Helper()
	f, ctx, srv, client, ops := g8Fixture(t)
	model, weights, cfg := omText, testModelSha(omText), testConfigHash(omText)
	if !armed {
		g8Armed(t, f, ctx, false)
		model, weights, cfg = "", "", ""
	}
	_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: id, Fee: 500, ModelId: model})
	require.NoError(t, err)
	members := g8Committee(t, f, ctx, id, ops)
	require.Len(t, members, 3)
	commit := func(mid, result string) *types.MsgCreateCommit {
		key := id + "__" + mid
		c := g8Vec(ops[mid], key, model, weights, cfg)
		c.ResultCommit = fixtureResultFor(key, result)
		return c
	}
	return f, ctx, srv, client, ops, members, commit
}

// s6NothingPaysOn asserts that no settlement or verification path pays or slashes on job `id` any more: each is
// refused, with a reason that contains `want`. VerifySemantic is retired (G154) and refuses every job before
// reading it, so it is asserted on that reason.
func s6NothingPaysOn(t *testing.T, srv types.MsgServer, ctx sdk.Context, client, id, want string) {
	t.Helper()
	for name, call := range map[string]func(sdk.Context) error{
		"SettleSemantic": func(c sdk.Context) error {
			_, err := srv.SettleSemantic(c, &types.MsgSettleSemantic{Creator: client, JobId: id})
			return err
		},
		"Payout": func(c sdk.Context) error {
			_, err := srv.Payout(c, &types.MsgPayout{Creator: client, JobId: id})
			return err
		},
		"SettlePay": func(c sdk.Context) error {
			_, err := srv.SettlePay(c, &types.MsgSettlePay{Creator: client, JobId: id, Amount: 500})
			return err
		},
		"FinalizeJob": func(c sdk.Context) error {
			_, err := srv.FinalizeJob(c, &types.MsgFinalizeJob{Creator: client, JobId: id})
			return err
		},
	} {
		cc, _ := ctx.CacheContext()
		require.ErrorContains(t, call(cc), want, "%s on a refunded job", name)
	}
	cc, _ := ctx.CacheContext()
	_, err := srv.VerifySemantic(cc, &types.MsgVerifySemantic{Creator: client, JobId: id})
	require.ErrorContains(t, err, "verify-semantic is retired", "VerifySemantic on a refunded job")
}

// One member answers, the two others never do, the model stays in force. Refunded at the expiry, with the
// registry armed or not (the Go default of a redundant chain). The absent members answer after the refund: their
// commits are stored, one of them an outlier, and no path pays or slashes on them.
func TestG8S6_AnIncompleteCommitteeOnALiveModelIsRefundedAtItsExpiry(t *testing.T) {
	for _, armed := range []bool{true, false} {
		t.Run(fmt.Sprintf("registry armed %v", armed), func(t *testing.T) {
			f, ctx, srv, client, ops, members, commit := s6Job(t, armed, "s6a")
			clientAcc := g8Acc(t, f, client)
			clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64() + 500
			opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
			_, err := srv.CreateCommit(ctx.WithBlockHeight(11), commit(members[0], "1,2,3"))
			require.NoError(t, err)
			due := g8Due(t, f, ctx, "s6a")
			s6Visits(t, f, ctx, due)
			g8Refunded(t, f, ctx, "s6a", clientAcc, clientBefore, ops, opsBefore, stakesBefore)

			late := ctx.WithBlockHeight(due + s6Late*1000 + 1)
			_, err = srv.CreateCommit(late, commit(members[1], "1,2,3"))
			require.NoError(t, err, "premise: a late answer is still taken")
			_, err = srv.CreateCommit(late, commit(members[2], "3,-6,3")) // orthogonal to "1,2,3": an outlier
			require.NoError(t, err)
			s6NothingPaysOn(t, srv, late, client, "s6a", s6Returned)
			g8Refunded(t, f, late, "s6a", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
		})
	}
}

// Two members agree, the third never answers. FinalizeJob rules on the two (a strict majority of the assigned
// committee) and slashes nobody; the job, marked "+finalized", stays unpaid. It is refunded at its expiry.
func TestG8S6_AFinalizedIncompleteCommitteeIsRefundedAtItsExpiry(t *testing.T) {
	f, ctx, srv, client, ops, members, commit := s6Job(t, true, "s6f")
	clientAcc := g8Acc(t, f, client)
	clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64() + 500
	opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
	for _, mid := range members[:2] {
		_, err := srv.CreateCommit(ctx.WithBlockHeight(11), commit(mid, "1,2,3"))
		require.NoError(t, err)
	}
	_, err := srv.FinalizeJob(ctx.WithBlockHeight(12), &types.MsgFinalizeJob{Creator: client, JobId: "s6f"})
	require.NoError(t, err, "premise: two agreeing answers out of three are a strict majority")
	_, err = srv.Payout(ctx.WithBlockHeight(12), &types.MsgPayout{Creator: client, JobId: "s6f"})
	require.ErrorContains(t, err, "incomplete committee", "premise: nothing can pay it")
	require.Equal(t, stakesBefore, g8Stakes(t, f, ops), "premise: the finalization slashed nobody")
	due := g8Due(t, f, ctx, "s6f")
	s6Visits(t, f, ctx, due)
	g8Refunded(t, f, ctx, "s6f", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
	// The verdict paths refuse it as already judged (jobK3Adjudicated), the paying paths as refunded.
	s6NothingPaysOn(t, srv, ctx.WithBlockHeight(due+s6Late*1000+1), client, "s6f", "already")
}

// The twins, since G154: the redundant settlement settles nothing. Its comparison by cosine is retired, and the
// raw one (Payout, FinalizeJob) wants a majority of equal commits, which honest embedding hashes, each naming its
// miner, do not form (this fixture's hashes are equal by construction). A complete committee left unsettled at its
// expiry, as it is or finalized, is refunded in full like an incomplete one, and nothing pays or slashes on it
// afterwards (job_expiry.go::canStillSettle). The job that can still settle, and is never refunded, is the
// optimistic one whose primary answered (g8_expiry_test.go::TestG8OptimisticPrimaryCommitIsNeverRefunded).
func TestG8S6_ACompleteRedundantCommitteeIsRefundedAtItsExpiry(t *testing.T) {
	for _, judged := range []string{"none", "FinalizeJob"} {
		t.Run(judged, func(t *testing.T) {
			f, ctx, srv, client, ops, members, commit := s6Job(t, true, "s6c")
			clientAcc := g8Acc(t, f, client)
			clientBefore := f.bank.balOf(clientAcc).AmountOf("udndr").Int64() + 500
			opsBefore, stakesBefore := g8Balances(t, f, ops), g8Stakes(t, f, ops)
			for _, mid := range members {
				_, err := srv.CreateCommit(ctx.WithBlockHeight(11), commit(mid, "1,2,3"))
				require.NoError(t, err)
			}
			if judged == "FinalizeJob" {
				_, err := srv.FinalizeJob(ctx.WithBlockHeight(12), &types.MsgFinalizeJob{Creator: client, JobId: "s6c"})
				require.NoError(t, err, "premise: three equal answers are a strict majority")
			}
			due := g8Due(t, f, ctx, "s6c")
			s6Visits(t, f, ctx, due)
			g8Refunded(t, f, ctx, "s6c", clientAcc, clientBefore, ops, opsBefore, stakesBefore)
			s6NothingPaysOn(t, srv, ctx.WithBlockHeight(due+s6Late*1000+1), client, "s6c", "already")
		})
	}
}
