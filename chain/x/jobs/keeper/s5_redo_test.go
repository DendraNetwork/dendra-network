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
)

// Consensus epoch 16, wave 5: the re-adjudication jury (G27). The exclusion by operator, and the
// sealed vote of the redo jury, concluded by a transaction or by the dispute's deadline. Fixtures in
// s5_sealed_verdicts_test.go and adr059_judges_test.go.

// s5Pool registers declared judges on a job ready for the three draws: frozen pool, job, revealed
// seed and block hash at height 1000.
func s5Pool(t *testing.T, f *fixture, jobId string, ids ...string) (sdk.Context, map[string]string) {
	t.Helper()
	ops := map[string]string{}
	for _, id := range ids {
		ops[id] = a59Miner(t, f, id, 1000)
	}
	a59Declare(t, f, 1000, ids...)
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, jobId, 1000))
	require.NoError(t, f.keeper.Job.Set(f.ctx, jobId, types.Job{JobId: jobId, State: "open+paid", Fee: 1000}))
	require.NoError(t, f.keeper.Beacon.Set(f.ctx, jobId, types.Beacon{JobId: jobId, Seed: "seed-public"}))
	require.NoError(t, f.keeper.BlockHash.Set(f.ctx, 1000, []byte("the-bench-block-hash")))
	return sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(1000), ops
}

// Rule: no jury seats a second identity of the primary's operator, nor a miner of the disputer, by
// operator or by the id its address derives. Twin: the other judges are seated.
func TestS5_NoJurySeatsTheOperatorOfThePrimaryOrOfTheDisputer(t *testing.T) {
	t.Run("audit jury", func(t *testing.T) {
		f := initFixture(t)
		ctx, ops := s5Pool(t, f, "jX", "pX", "j1", "j2", "j3")
		// A second identity of the primary's operator.
		require.NoError(t, f.keeper.Miner.Set(f.ctx, "pX-twin", types.Miner{MinerId: "pX-twin", Operator: ops["pX"], Creator: ops["pX"], Stake: 1000}))
		require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, "pX-twin", 0))
		a59Declare(t, f, 1000, "pX-twin")
		got, err := f.keeper.DrawAuditCommitteeForTest(ctx, "s", "jX", "pX", "")
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"j1", "j2", "j3"}, got, "the primary's twin identity is not a juror")
		got, err = f.keeper.DrawAuditCommitteeForTest(ctx, "s", "jX", "pX", ops["j1"])
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"j2", "j3"}, got, "nor the disputer's miner, named by its address")
	})
	t.Run("redo jury", func(t *testing.T) {
		f := initFixture(t)
		ids := []string{"r0", "r1", "r2", "r3", "r4", "r5", "r6", "r7"}
		ctx, ops := s5Pool(t, f, "jY", ids...)
		disputer := ops["r7"]
		// The id the disputer's address derives, registered by someone else's hand.
		bz, err := f.addressCodec.StringToBytes(disputer)
		require.NoError(t, err)
		derived, err := types.DeriveMinerID(bz)
		require.NoError(t, err)
		require.NoError(t, f.keeper.Miner.Set(f.ctx, derived, types.Miner{MinerId: derived, Operator: ssAddr20(t, f, "s5-other"), Stake: 1000}))
		require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, derived, 0))
		a59Declare(t, f, 1000, derived)
		require.NoError(t, f.keeper.AnchorRedoCommitteeForTest(ctx, "jY", "", disputer))
		raw, err := f.keeper.AuditCommittee.Get(ctx, keeper.RedoAnchorKeyForTest("jY"))
		require.NoError(t, err)
		seats := splitNonEmpty(raw)
		require.NotContains(t, seats, "r7", "the disputer's own miner does not judge its accusation")
		require.NotContains(t, seats, derived, "nor the id its address derives")
		require.NotEmpty(t, seats, "premise: the others are drawn")
	})
}

func s5SealJ(f *fixture, srv types.MsgServer, h int64, jobId, id, op string, jury types.JuryKind, vote types.VerdictVote, salt string) error {
	_, err := srv.SealVerdict(s5At(f, h), &types.MsgSealVerdict{
		Creator: op, JobId: jobId, MinerId: id, Jury: jury, Round: 1,
		Seal: types.SealOf(s5Chain, jobId, id, jury, 1, vote, salt),
	})
	return err
}

func s5RevealJ(f *fixture, srv types.MsgServer, h int64, jobId, id, op string, jury types.JuryKind, vote types.VerdictVote, salt string) error {
	_, err := srv.RevealVerdict(s5At(f, h), &types.MsgRevealVerdict{
		Creator: op, JobId: jobId, MinerId: id, Jury: jury, Round: 1, Vote: vote, Salt: salt,
	})
	return err
}

// s5RedoCase is a human dispute of an optimistic job with no audit jury and a sealed redo jury of
// five seats, anchored at 1 (commit up to 11, reveal up to 16), the bond 500 in escrow.
func s5RedoCase(t *testing.T, state string) (*fixture, types.MsgServer, []string, []string, string) {
	t.Helper()
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p := keeper.RedundantTestParams()
	p.VerificationMode = 1
	p.SealedVerdicts, p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = true, 10, 5, 1
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	aeFundModule(f)
	a59Miner(t, f, "pR", 1_000_000)
	ids := make([]string, 5)
	ops := make([]string, 5)
	for i := range ids {
		ids[i] = fmt.Sprintf("x%d", i)
		ops[i] = a59Miner(t, f, ids[i], 1000)
	}
	a59Declare(t, f, 1, ids...)
	redoAnchor(f, t, "jR5", ids...)
	_, err := f.keeper.OpenSealedRoundForTest(f.ctx, keeper.RedoAnchorKeyForTest("jR5"), 1, p)
	require.NoError(t, err)
	disp, err := f.addressCodec.BytesToString(sdk.AccAddress([]byte("disputer_s5_redo____")))
	require.NoError(t, err)
	client, err := f.addressCodec.BytesToString(sdk.AccAddress([]byte("client_s5_redo______")))
	require.NoError(t, err)
	require.NoError(t, gvSetJob(f, f.ctx, "jR5", types.Job{
		JobId: "jR5", State: state, MinerId: "pR", Client: client, Fee: 100000,
		Disputer: disp, DisputeHeight: 1, DisputeBond: 500,
	}))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jR5", 70000))
	require.NoError(t, f.keeper.HeldSince.Set(f.ctx, "jR5", 1))
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jR5__humandispute", disp))
	// The anchored work committee is the primary alone, so the original committee the redo tally
	// excludes holds none of the redo seats.
	require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, "jR5", "pR"))
	return f, srv, ids, ops, disp
}

// Rule: the redo jury votes sealed, and AdjudicateDispute decides on its reveals, once they are final,
// at the bar of the audit jury.
func TestS5_ASealedRedoJuryDecidesOnItsRevealsOnceFinal(t *testing.T) {
	f, srv, ids, ops, disp := s5RedoCase(t, "open+paid+optimistic+disputed")
	for i, id := range ids {
		v := vInv
		if i == 4 {
			v = vVal
		}
		require.NoError(t, s5SealJ(f, srv, 3, "jR5", id, ops[i], s5Redo, v, s5Salt(i)))
	}
	adj := func(h int64) error {
		_, err := srv.AdjudicateDispute(s5At(f, h), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
		return err
	}
	require.ErrorIs(t, adj(8), sdkerrors.ErrInvalidRequest, "the redo jury is still committing")
	for i, id := range ids[:4] {
		require.NoError(t, s5RevealJ(f, srv, 12, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
	}
	require.ErrorIs(t, adj(13), sdkerrors.ErrInvalidRequest, "one seal still closed")
	require.NoError(t, s5RevealJ(f, srv, 13, "jR5", ids[4], ops[4], s5Redo, vVal, s5Salt(4)))
	require.NoError(t, adj(14), "every seal opened: four invalid of five reach the bar")
	require.Contains(t, s5State(t, f, "jR5"), "+resolved+adjudicated")
	m, err := f.keeper.Miner.Get(f.ctx, "pR")
	require.NoError(t, err)
	require.Less(t, m.Stake, uint64(1_000_000), "the primary is slashed")
}

// Rule: with sealed verdicts armed, the redo draw opens the jury's sealed clock. Twin: unarmed, none.
func TestS5_TheRedoDrawOpensASealedClockWhenArmed(t *testing.T) {
	for _, sealed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sealed=%v", sealed), func(t *testing.T) {
			f := initFixture(t)
			ctx, _ := s5Pool(t, f, "jZ", "z0", "z1", "z2", "z3", "z4", "z5", "z6")
			p := keeper.RedundantTestParams()
			p.SealedVerdicts, p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = sealed, 10, 5, 1
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			require.NoError(t, f.keeper.AnchorRedoCommitteeForTest(ctx, "jZ", "", ""))
			r, err := f.keeper.VerdictRounds.Get(ctx, keeper.RedoAnchorKeyForTest("jZ"))
			if sealed {
				require.NoError(t, err)
				require.Equal(t, int64(1010), r.CommitEnd)
				require.Equal(t, int64(1015), r.RevealEnd)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// Rule: the sealed redo tally excludes the original committee, like the re-commit path.
func TestS5_TheSealedRedoTallyExcludesTheOriginalCommittee(t *testing.T) {
	f, srv, ids, ops, disp := s5RedoCase(t, "open+paid+optimistic+disputed")
	require.NoError(t, f.keeper.WorkCommittee.Set(f.ctx, "jR5", "pR,"+ids[0])) // x0 sat on the original committee
	for i, id := range ids {
		require.NoError(t, s5SealJ(f, srv, 3, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
	}
	for i, id := range ids[:4] {
		require.NoError(t, s5RevealJ(f, srv, 12, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
	}
	_, err := srv.AdjudicateDispute(s5At(f, 17), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "three counted invalid: x0's vote is not counted, below the floor of 4")
	require.NotContains(t, s5State(t, f, "jR5"), "resolved")
}

// Rule: a sealed redo jury judges an optimistic primary only.
func TestS5_ASealedRedoJuryDoesNotJudgeARedundantSettlement(t *testing.T) {
	f, srv, _, _, disp := s5RedoCase(t, "open+paid+disputed")
	_, err := srv.AdjudicateDispute(s5At(f, 17), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest)
	require.Contains(t, err.Error(), "optimistic primary only")
}

// Rule: the dispute's deadline waits for the redo jury, then concludes it as a transaction would;
// below the bar it falls back to the silent-jury branch (release, bond returned).
func TestS5_TheDisputeDeadlineConcludesASealedRedoJury(t *testing.T) {
	t.Run("at the bar", func(t *testing.T) {
		f, srv, ids, ops, _ := s5RedoCase(t, "open+paid+optimistic+disputed")
		for i, id := range ids[:4] {
			require.NoError(t, s5SealJ(f, srv, 3, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
			require.NoError(t, s5RevealJ(f, srv, 12, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
		}
		require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(6), "jR5")))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 6)))
		require.NotContains(t, s5State(t, f, "jR5"), "resolved", "the redo jury is still voting")
		moved, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(17), "jR5"))
		require.NoError(t, err)
		require.True(t, moved, "the deadline moves past the reveal phase")
		require.NoError(t, f.keeper.EndBlock(s5At(f, 17)))
		require.Contains(t, s5State(t, f, "jR5"), "+resolved+adjudicated", "concluded as AdjudicateDispute would")
	})
	t.Run("below the bar", func(t *testing.T) {
		f, srv, ids, ops, _ := s5RedoCase(t, "open+paid+optimistic+disputed")
		for i, id := range ids[:2] {
			require.NoError(t, s5SealJ(f, srv, 3, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
			require.NoError(t, s5RevealJ(f, srv, 12, "jR5", id, ops[i], s5Redo, vInv, s5Salt(i)))
		}
		require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(17), "jR5")))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 17)))
		state := s5State(t, f, "jR5")
		require.Contains(t, state, "+resolved")
		require.NotContains(t, state, "adjudicated", "the silent-jury branch, not a verdict")
		job, err := f.keeper.Job.Get(f.ctx, "jR5")
		require.NoError(t, err)
		require.Zero(t, job.DisputeBond, "the bond is returned: a jury that did not reach the bar is the network's failure")
	})
}

// Rule: on a sealed redo jury a re-commit in the open is no answer.
func TestS5_OnASealedRedoJuryARecommitIsNoAnswer(t *testing.T) {
	f, srv, ids, ops, _ := s5RedoCase(t, "open+paid+optimistic+disputed")
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.SealedVerdicts = false // the jury stays sealed: its mode was fixed at its anchor
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	_, err = srv.CreateCommit(s5At(f, 5), &types.MsgCreateCommit{Creator: ops[0], JobId: "jR5__redo__" + ids[0], ResultCommit: "1,0,0"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "the jury votes sealed: refused even with the switch off")
	require.NoError(t, f.keeper.Commit.Set(f.ctx, "jR5__redo__"+ids[0], types.Commit{ResultCommit: "1,0,0"})) // planted past the handler
	_, err = f.keeper.MinerLastVerdictHeight.Get(f.ctx, ids[0])
	require.Error(t, err, "a re-commit in the open on a sealed redo jury dates nothing")
	require.NoError(t, s5SealJ(f, srv, 5, "jR5", ids[1], ops[1], s5Redo, vVal, s5Salt(1)))
	require.NoError(t, s5RevealJ(f, srv, 12, "jR5", ids[1], ops[1], s5Redo, vVal, s5Salt(1)))
	last, err := f.keeper.MinerLastVerdictHeight.Get(f.ctx, ids[1])
	require.NoError(t, err)
	require.Equal(t, uint64(12), last, "the reveal is the answer")
	// The conclusion bills the audit jury's seats (judge.go::recordMissedDraws), reading the redo jury too
	// for a judge seated on both. x0 also sits on this job's audit jury, in the open: its re-commit on
	// the sealed redo jury is still no answer there, so the seat is billed.
	require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, "jR5", ids[0]))
	f.keeper.ClearAuditCommitteeForTest(f.ctx, "jR5")
	require.Equal(t, uint64(1), a59Missed(t, f, ids[0]), "the planted re-commit is no answer: billed at the conclusion")
}
