package keeper_test

import (
	"strings"
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Consensus epoch 16, the fixes of the adversarial review of S5 (review_s5_test.go holds the
// reviewer's own benches) and two mutants the integration replay left alive.

// Rule: G90 reads the jury's electorate, which never holds the primary. A primary seated on its own jury
// (a state no draw writes, carried or imported) that reveals valid does not lift three valid votes to
// the floor of four. Kills the mutant that drops `mid == primId` from judge_pay.go::sealedVoteCounts.
func TestS5_G90DoesNotCountThePrimarysOwnVote(t *testing.T) {
	due, state := s5G90(t, s5Votes(vVal, vVal, vVal), 5000, func(f *fixture, j *types.Job) {
		raw, err := f.keeper.AuditCommittee.Get(f.ctx, j.JobId)
		require.NoError(t, err)
		require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, j.JobId, raw+","+j.MinerId))
		require.NoError(t, f.keeper.VerdictReveals.Set(f.ctx, collections.Join(j.JobId, j.MinerId),
			types.VerdictReveal{JuryKey: j.JobId, MinerId: j.MinerId, Round: 1, Vote: vVal}))
	})
	require.Contains(t, state, "+resolved+unwound", "premise: the audit is unwound")
	require.Zero(t, due, "three valid votes of the jury and the primary's own: below the floor of four")
}

// Rule (R172): G90 is withheld when the abstentions alone make the jury miss its bar, that is when
// valid < bar <= valid + abstentions; it still pays when mute seats make the bar fall. Nine seats, bar 6,
// four valid votes, both sides of the border:
//   - two abstentions: valid + abstentions = 6, at the bar, withheld;
//   - one abstention: 5, one short of the bar, paid (the other four seats are mute);
//   - no abstention: the five other seats are mute, paid.
func TestS5_G90IsWithheldWhenAbstentionsSinkTheBar(t *testing.T) {
	for name, tc := range map[string]struct {
		votes []types.VerdictVote
		due   uint64
	}{
		"abstentions at the bar":  {s5Votes(vVal, vVal, vVal, vVal, vAbs, vAbs), 0},
		"abstentions one short":   {s5Votes(vVal, vVal, vVal, vVal, vAbs), 35000},
		"mute seats sink the bar": {s5Votes(vVal, vVal, vVal, vVal), 35000},
	} {
		t.Run(name, func(t *testing.T) {
			due, state := s5G90(t, tc.votes, 5000, nil)
			require.Contains(t, state, "+resolved+unwound", "premise: four valid of nine is below the bar of six")
			require.Equal(t, tc.due, due)
		})
	}
}

// Rule (R172): an abstention answers, so it is not billed, but it clears no missed draw already counted;
// a judgement, valid or invalid, clears them. ABSTAIN_ANSWER is an abstention too.
func TestS5_AnAbstentionClearsNoMissedDraw(t *testing.T) {
	for _, tc := range []struct {
		vote types.VerdictVote
		want uint64
	}{{vAbs, 2}, {vAbsAns, 2}, {vVal, 0}, {vInv, 0}} {
		t.Run(tc.vote.String(), func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			ids, ops := s5Sealed(t, f, "jM", 3)
			require.NoError(t, f.keeper.MinerMissedDraws.Set(f.ctx, ids[0], 2))
			require.NoError(t, s5Seal(f, srv, 3, "jM", ids[0], ops[0], tc.vote, s5Salt(0)))
			require.NoError(t, s5Reveal(f, srv, 12, "jM", ids[0], ops[0], tc.vote, s5Salt(0)))
			require.Equal(t, tc.want, a59Missed(t, f, ids[0]))
		})
	}
}

// Rule (R3): a seal carried by a genesis names the chain id it was made under; one without is refused,
// since its reveal could never open it.
func TestS5_AGenesisSealNamesItsChainID(t *testing.T) {
	gs := types.DefaultGenesis()
	gs.VerdictSeals = []types.VerdictSeal{{JuryKey: "jG", MinerId: "m1", Round: 1, Seal: strings.Repeat("a", 64)}}
	err := gs.Validate()
	require.Error(t, err)
	require.Contains(t, err.Error(), "empty chain id")
}

// Rule (R4, replaced: the jury reads only the addresses a primary proves it holds): the primary's payee is a label its creator names for free, not an
// address it proves it holds (audit_committee.go::juryExclusions). A miner whose operator is the address the
// primary is paid at keeps its replacement seat on the primary's jury, as it does when the primary is paid at its
// own operator (the twin).
func TestS5_NoJurySeatsTheOperatorOfThePrimarysPayee(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(map[bool]string{true: "linked", false: "twin"}[linked], func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			ids, ops, _ := s5Rounds(t, f, "jQ", 5, 0, 2)
			alt := "x59-jQ-alt"
			altOp := a59Miner(t, f, alt, 1000)
			a59Declare(t, f, 1, alt)
			if linked {
				s5SetPayee(t, f, "p59-jQ", altOp)
			}
			for i := 0; i < 2; i++ {
				require.NoError(t, s5SealR(f, srv, 3, "jQ", ids[i], ops[i], 1, vInv, s5Salt(i)))
			}
			require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
			require.Contains(t, s5Seats(t, f, "jQ"), alt, "the only free candidate is seated, whatever payee the primary names")
		})
	}
}

// Rule: a candidate is excluded by its operator even when it and the primary are both paid elsewhere.
// Neither payee links them then: only the primary's operator, recorded by juryExclusions, and the
// candidate's operator, read by excludedFromJury, do. Twin: the same miner under its own operator is
// seated.
func TestS5_AnOperatorLinkedCandidatePaidElsewhereIsExcluded(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(map[bool]string{true: "linked", false: "twin"}[linked], func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			ids, ops, _ := s5Rounds(t, f, "jO", 5, 0, 2)
			alt := "x59-jO-alt"
			a59Miner(t, f, alt, 1000)
			a59Declare(t, f, 1, alt)
			m, err := f.keeper.Miner.Get(f.ctx, alt)
			require.NoError(t, err)
			m.PayoutAddress = ssAddr20(t, f, "s5-paid-elsewhere")
			s5SetPayee(t, f, "p59-jO", ssAddr20(t, f, "s5-primary-elsewhere"))
			if linked {
				m.Operator = s5Operator(t, f, "p59-jO")
			}
			require.NoError(t, f.keeper.Miner.Set(f.ctx, alt, m))
			for i := 0; i < 2; i++ {
				require.NoError(t, s5SealR(f, srv, 3, "jO", ids[i], ops[i], 1, vInv, s5Salt(i)))
			}
			require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
			if linked {
				require.NotContains(t, s5Seats(t, f, "jO"), alt, "the primary's operator took a seat through an identity paid elsewhere")
			} else {
				require.Contains(t, s5Seats(t, f, "jO"), alt, "premise: the only free candidate is seated")
			}
		})
	}
}
