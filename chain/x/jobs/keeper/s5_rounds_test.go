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

// Consensus epoch 16, wave 2: replacement rounds of a sealed audit jury, billing of the replaced
// seats, and the unwind at the end of the last round. Fixtures in s5_sealed_verdicts_test.go.

// s5Rounds opens a sealed audit on `jobId` with `seats` seats and `spare` further declared judges
// outside the jury, the jury allowed `maxRounds` rounds. Clock: anchored at 1, commit up to 11,
// reveal up to 16. It returns seats, their operators, and the spare judges with their operators.
func s5Rounds(t *testing.T, f *fixture, jobId string, seats, spare int, maxRounds uint64) ([]string, []string, map[string]string) {
	t.Helper()
	ids, ops := a59Audit(t, f, jobId, seats, 999999)
	require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, jobId, 1))
	spares := map[string]string{}
	for i := 0; i < spare; i++ {
		id := fmt.Sprintf("x59-%s-%d", jobId, i)
		spares[id] = a59Miner(t, f, id, 1000)
		a59Declare(t, f, 1, id)
	}
	p := s5Params(t, f)
	p.AuditMaxRounds = maxRounds
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	_, err := f.keeper.OpenSealedRoundForTest(f.ctx, jobId, 1, p)
	require.NoError(t, err)
	require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(int64(999999), jobId)))
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(16), jobId)))
	return ids, ops, spares
}

func s5SealR(f *fixture, srv types.MsgServer, h int64, jobId, id, op string, round uint64, vote types.VerdictVote, salt string) error {
	_, err := srv.SealVerdict(s5At(f, h), &types.MsgSealVerdict{
		Creator: op, JobId: jobId, MinerId: id, Jury: s5Audit, Round: round,
		Seal: types.SealOf(s5Chain, jobId, id, s5Audit, round, vote, salt),
	})
	return err
}

func s5RevealR(f *fixture, srv types.MsgServer, h int64, jobId, id, op string, round uint64, vote types.VerdictVote, salt string) error {
	_, err := srv.RevealVerdict(s5At(f, h), &types.MsgRevealVerdict{
		Creator: op, JobId: jobId, MinerId: id, Jury: s5Audit, Round: round, Vote: vote, Salt: salt,
	})
	return err
}

func s5Seats(t *testing.T, f *fixture, jobId string) []string {
	t.Helper()
	raw, err := f.keeper.AuditCommittee.Get(f.ctx, jobId)
	require.NoError(t, err)
	return splitNonEmpty(raw)
}

// Rule: below the bar at the end of the commit phase, the mute seats are billed, retired and
// replaced; the seals already made stay; the deadline moves with the new clock; the replacements
// vote in round 2 and the jury concludes on both rounds' reveals.
func TestS5_AJuryBelowTheBarReplacesItsMuteSeatsAndConcludes(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops, spares := s5Rounds(t, f, "jR2", 5, 4, 2)
	for i := 0; i < 2; i++ { // two seals of five: below the bar of 4
		require.NoError(t, s5SealR(f, srv, 3, "jR2", ids[i], ops[i], 1, vInv, s5Salt(i)))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))

	seats := s5Seats(t, f, "jR2")
	require.Len(t, seats, 5, "three mute seats out, three replacements in")
	require.Equal(t, ids[:2], seats[:2], "the seals already made stay, in their anchored order")
	fresh := seats[2:]
	for _, id := range fresh {
		_, spare := spares[id]
		require.True(t, spare, "a replacement comes from the candidates outside the jury, never a retired seat: %s", id)
	}
	for _, id := range ids[2:] {
		require.Equal(t, uint64(1), a59Missed(t, f, id), "a replaced mute seat is billed when it leaves")
	}
	for _, id := range ids[:2] {
		require.Equal(t, uint64(0), a59Missed(t, f, id))
	}
	r, err := f.keeper.VerdictRounds.Get(f.ctx, "jR2")
	require.NoError(t, err)
	require.Equal(t, uint64(2), r.Round)
	require.Equal(t, int64(21), r.CommitEnd)
	require.Equal(t, int64(26), r.RevealEnd)
	require.ElementsMatch(t, ids[2:], r.Retired)
	old, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(16), "jR2"))
	require.NoError(t, err)
	require.False(t, old, "the old deadline is gone")
	moved, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(26), "jR2"))
	require.NoError(t, err)
	require.True(t, moved, "the deadline is the end of the new reveal phase")
	again, err := f.keeper.PendingVerdictPhase.Has(f.ctx, collections.Join(int64(21), "jR2"))
	require.NoError(t, err)
	require.False(t, again, "round 2 is the last: no further phase check")

	// A retired seat may no longer seal; a round-1 seat may not seal again; a replacement seals in round 2.
	require.ErrorIs(t, s5SealR(f, srv, 15, "jR2", ids[2], ops[2], 2, vInv, s5Salt(2)), sdkerrors.ErrUnauthorized)
	require.ErrorIs(t, s5SealR(f, srv, 15, "jR2", ids[0], ops[0], 2, vVal, s5Salt(9)), sdkerrors.ErrInvalidRequest)
	require.ErrorIs(t, s5SealR(f, srv, 15, "jR2", fresh[0], spares[fresh[0]], 1, vInv, s5Salt(10)), sdkerrors.ErrInvalidRequest, "a replacement seals in the current round")
	for i, id := range fresh[:2] {
		require.NoError(t, s5SealR(f, srv, 15, "jR2", id, spares[id], 2, vInv, s5Salt(10+i)))
	}
	require.ErrorIs(t, s5RevealR(f, srv, 18, "jR2", ids[0], ops[0], 1, vInv, s5Salt(0)), sdkerrors.ErrInvalidRequest, "nothing is revealed before the last commit phase is over")
	for i := 0; i < 2; i++ {
		require.NoError(t, s5RevealR(f, srv, 22, "jR2", ids[i], ops[i], 1, vInv, s5Salt(i)), "a round-1 seal is opened with its own round")
	}
	for i, id := range fresh[:2] {
		require.NoError(t, s5RevealR(f, srv, 22, "jR2", id, spares[id], 2, vInv, s5Salt(10+i)))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 26)))
	require.Contains(t, s5State(t, f, "jR2"), "+resolved+clawed+quorum", "four invalid across two rounds reach the bar")
	require.Equal(t, uint64(1), a59Missed(t, f, fresh[2]), "the mute replacement is billed at the conclusion")
	for _, id := range ids[2:] {
		require.Equal(t, uint64(1), a59Missed(t, f, id), "a retired seat is billed once, not again at the conclusion")
	}
}

// Rule: no replacement when the seals reach the bar, when the jury is in its last round
// (max rounds 1), or when the seed is not decentralised.
func TestS5_NoReplacementAtTheBarInTheLastRoundOrOnACentralisedSeed(t *testing.T) {
	t.Run("seals at the bar", func(t *testing.T) {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		ids, ops, _ := s5Rounds(t, f, "jB", 5, 4, 2)
		for i := 0; i < 4; i++ {
			require.NoError(t, s5SealR(f, srv, 3, "jB", ids[i], ops[i], 1, vVal, s5Salt(i)))
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
		require.Equal(t, ids, s5Seats(t, f, "jB"))
		require.Equal(t, uint64(0), a59Missed(t, f, ids[4]), "nobody is billed before the conclusion")
	})
	t.Run("one round only", func(t *testing.T) {
		f := initFixture(t)
		ids, _, _ := s5Rounds(t, f, "jO", 5, 4, 1)
		has, err := f.keeper.PendingVerdictPhase.Has(f.ctx, collections.Join(int64(11), "jO"))
		require.NoError(t, err)
		require.False(t, has, "a one-round jury books no phase check")
		require.NoError(t, f.keeper.PendingVerdictPhase.Set(f.ctx, collections.Join(int64(11), "jO")))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
		require.Equal(t, ids, s5Seats(t, f, "jO"), "even with an appointment, the last round is never replaced")
	})
	t.Run("no frozen pool", func(t *testing.T) {
		f := initFixture(t)
		ids, _, _ := s5Rounds(t, f, "jF", 5, 4, 2)
		require.NoError(t, f.keeper.JobPoolFreezeHeight.Remove(f.ctx, "jF"))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)), "a candidate set that cannot be built never stops the block")
		require.Equal(t, ids, s5Seats(t, f, "jF"))
	})
	t.Run("centralised seed", func(t *testing.T) {
		f := initFixture(t)
		ids, _, _ := s5Rounds(t, f, "jC", 5, 4, 2)
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		p.CommitteeSeedSource = 1
		require.NoError(t, f.keeper.Params.Set(f.ctx, p))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
		require.Equal(t, ids, s5Seats(t, f, "jC"), "a proposer must not choose the replacements")
		skipped := false
		for _, ev := range sdk.UnwrapSDKContext(f.ctx).EventManager().Events() {
			if ev.Type == "audit_round_skipped" {
				skipped = true
			}
		}
		require.True(t, skipped)
	})
	t.Run("stale appointment", func(t *testing.T) {
		f := initFixture(t)
		ids, _, _ := s5Rounds(t, f, "jS", 5, 4, 2)
		require.NoError(t, f.keeper.PendingVerdictPhase.Set(f.ctx, collections.Join(int64(9), "jS")))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 9)))
		require.Equal(t, ids, s5Seats(t, f, "jS"), "an appointment that is not the end of the commit phase does nothing")
	})
}

// Rule: a sealed jury that finished voting without reaching the bar is unwound at the end of its
// last round, the unwind switch being off. Twin: a jury in the open, below the bar with the switch off,
// defers as in epoch 15.
func TestS5_AClosedSealedJuryIsUnwoundAtTheEndOfItsLastRound(t *testing.T) {
	// Switch off, and switch armed with a debt far younger than its bound: neither is read.
	for _, unwind := range []uint64{0, 17280} {
		t.Run(fmt.Sprintf("audit_unwind_blocks=%d", unwind), func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			ids, ops := s5Sealed(t, f, "jU", 5)
			p, err := f.keeper.Params.Get(f.ctx)
			require.NoError(t, err)
			p.AuditUnwindBlocks = unwind
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			for i := 0; i < 2; i++ {
				require.NoError(t, s5Seal(f, srv, 3, "jU", ids[i], ops[i], vVal, s5Salt(i)))
				require.NoError(t, s5Reveal(f, srv, 12, "jU", ids[i], ops[i], vVal, s5Salt(i)))
			}
			require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
			require.Contains(t, s5State(t, f, "jU"), "+resolved+unwound", "a 15-block-old debt, unwound because the vote is over")
			_, hErr := f.keeper.HeldFee.Get(f.ctx, "jU")
			require.Error(t, hErr, "the retention went back to the client")
		})
	}

	g := initFixture(t)
	gids, _ := a59Audit(t, g, "jK", 5, 6)
	for _, id := range gids[:2] {
		aeVerdict(g, t, "jK", id, "x")
	}
	require.NoError(t, g.keeper.EndBlock(aeCtx6(g)))
	job, err := g.keeper.Job.Get(g.ctx, "jK")
	require.NoError(t, err)
	require.NotContains(t, job.State, "resolved", "a jury in the open below the bar defers, as in epoch 15")
}

// Rule: the number of rounds is bounded when sealed, and the unwind may not fire before the last
// possible round has voted.
func TestS5_ParamsBoundTheRoundsAndTheUnwindCoversTheLastRound(t *testing.T) {
	ok := keeper.RedundantTestParams()
	ok.SealedVerdicts = true
	ok.VerdictCommitBlocks = 120
	ok.VerdictRevealBlocks = 60
	ok.AuditMaxRounds = 2
	keeper.RequireValidButForTheMode(t, ok)
	for name, m := range map[string]func(*types.Params){
		"zero rounds":        func(p *types.Params) { p.AuditMaxRounds = 0 },
		"five rounds":        func(p *types.Params) { p.AuditMaxRounds = types.MaxAuditRounds + 1 },
		"unwind before last": func(p *types.Params) { p.AuditUnwindBlocks = 299; p.AuditResolveTimeout = 100 },
	} {
		p := ok
		m(&p)
		require.Error(t, keeper.ValidateButForTheMode(p), name)
	}
	p := ok
	p.AuditUnwindBlocks = 300
	p.AuditResolveTimeout = 100
	keeper.RequireValidButForTheMode(t, p, "2 x 120 + 60 = 300 is allowed")
	off := keeper.RedundantTestParams()
	off.AuditMaxRounds = 0
	keeper.RequireValidButForTheMode(t, off, "unarmed, the rounds are not read")
}

// Rule: the rules of a jury and its phase appointment travel through genesis.
func TestS5_TheRoundRulesAndThePhaseAppointmentTravel(t *testing.T) {
	f := initFixture(t)
	s5Rounds(t, f, "jT2", 3, 0, 2)
	gs, err := f.keeper.ExportGenesis(s5At(f, 4))
	require.NoError(t, err)
	require.Equal(t, []types.PendingEntry{{BlocksRemaining: 7, Id: "jT2"}}, gs.PendingVerdictPhase)
	require.Len(t, gs.VerdictRounds, 1)
	require.Equal(t, uint64(2), gs.VerdictRounds[0].MaxRounds)
	require.Equal(t, uint64(10), gs.VerdictRounds[0].CommitBlocks)

	g := initFixture(t)
	carried := types.DefaultGenesis()
	carried.VerdictRounds, carried.PendingVerdictPhase = gs.VerdictRounds, gs.PendingVerdictPhase
	require.NoError(t, g.keeper.InitGenesis(sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(50), *carried))
	has, err := g.keeper.PendingVerdictPhase.Has(g.ctx, collections.Join(int64(57), "jT2"))
	require.NoError(t, err)
	require.True(t, has)
	r, err := g.keeper.VerdictRounds.Get(g.ctx, "jT2")
	require.NoError(t, err)
	require.Equal(t, int64(57), r.CommitEnd, "the appointment and the clock re-anchor together")
	require.Equal(t, uint64(2), r.MaxRounds)

	bad := types.GenesisState{Params: keeper.RedundantTestParams(), VerdictRounds: []types.VerdictRoundEntry{{JuryKey: "j", Round: 3, MaxRounds: 2}}}
	require.Error(t, keeper.ValidateButForTheMode(bad), "a round beyond its max")
}
