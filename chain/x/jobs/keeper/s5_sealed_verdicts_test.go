package keeper_test

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/header"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Consensus epoch 16, wave 1: sealed verdicts. One case per rule, driving the shipped handlers, the
// shipped tally and the shipped EndBlocker. The audit fixture is a59Audit (adr059_judges_test.go):
// declared judges with operators, anchored on the audit jury, a primary, a held fee.

const s5Chain = "dendra-s5-test"

const (
	s5Audit = types.JuryKind_JURY_KIND_AUDIT
	s5Redo  = types.JuryKind_JURY_KIND_REDO
	vInv    = types.VerdictVote_VERDICT_VOTE_INVALID
	vVal    = types.VerdictVote_VERDICT_VOTE_VALID
	vAbs    = types.VerdictVote_VERDICT_VOTE_ABSTAIN
	vAbsAns = types.VerdictVote_VERDICT_VOTE_ABSTAIN_ANSWER
)

// s5Salt is a 32-byte salt in lowercase hex that contains letters, so that an upper-case spelling
// differs from it.
func s5Salt(i int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("s5-salt-%d", i)))
	return hex.EncodeToString(sum[:])
}

func s5At(f *fixture, h int64) sdk.Context {
	return sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h).WithChainID(s5Chain).
		WithHeaderInfo(header.Info{Height: h, AppHash: []byte(fmt.Sprintf("ah%d", h)), ChainID: s5Chain})
}

// s5Params arms sealed verdicts with a commit phase of 10 blocks and a reveal phase of 5.
func s5Params(t *testing.T, f *fixture) types.Params {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.SealedVerdicts = true
	p.VerdictCommitBlocks = 10
	p.VerdictRevealBlocks = 5
	p.AuditMaxRounds = 1
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	return p
}

// s5Sealed opens a sealed audit on `jobId`, anchored at height 1: commit phase up to 11, reveal
// phase 12 to 16, deadline at 16.
func s5Sealed(t *testing.T, f *fixture, jobId string, seats int) ([]string, []string) {
	t.Helper()
	ids, ops := a59Audit(t, f, jobId, seats, 999999)
	p := s5Params(t, f)
	r, err := f.keeper.OpenSealedRoundForTest(f.ctx, jobId, 1, p)
	require.NoError(t, err)
	require.Equal(t, int64(11), r.CommitEnd)
	require.Equal(t, int64(16), r.RevealEnd)
	require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(int64(999999), jobId)))
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(r.RevealEnd, jobId)))
	return ids, ops
}

func s5Seal(f *fixture, srv types.MsgServer, h int64, jobId, id, op string, vote types.VerdictVote, salt string) error {
	_, err := srv.SealVerdict(s5At(f, h), &types.MsgSealVerdict{
		Creator: op, JobId: jobId, MinerId: id, Jury: s5Audit, Round: 1,
		Seal: types.SealOf(s5Chain, jobId, id, s5Audit, 1, vote, salt),
	})
	return err
}

func s5Reveal(f *fixture, srv types.MsgServer, h int64, jobId, id, op string, vote types.VerdictVote, salt string) error {
	_, err := srv.RevealVerdict(s5At(f, h), &types.MsgRevealVerdict{
		Creator: op, JobId: jobId, MinerId: id, Jury: s5Audit, Round: 1, Vote: vote, Salt: salt,
	})
	return err
}

func s5State(t *testing.T, f *fixture, jobId string) string {
	t.Helper()
	job, err := f.keeper.Job.Get(f.ctx, jobId)
	require.NoError(t, err)
	return job.State
}

// Rule: one vote has one seal, bound to the chain, the job, the seat, the jury, the round and the
// vote; a salt has one spelling; the jury key is the anchor key.
func TestS5_SealOfBindsEveryFieldAndHasOneSpelling(t *testing.T) {
	base := types.SealOf("c", "j", "m", s5Audit, 1, vInv, s5Salt(0))
	require.True(t, types.IsLowerHex(base, types.VerdictSealHexLen))
	for name, other := range map[string]string{
		"chain": types.SealOf("c2", "j", "m", s5Audit, 1, vInv, s5Salt(0)),
		"job":   types.SealOf("c", "j2", "m", s5Audit, 1, vInv, s5Salt(0)),
		"miner": types.SealOf("c", "j", "m2", s5Audit, 1, vInv, s5Salt(0)),
		"jury":  types.SealOf("c", "j", "m", s5Redo, 1, vInv, s5Salt(0)),
		"round": types.SealOf("c", "j", "m", s5Audit, 2, vInv, s5Salt(0)),
		"vote":  types.SealOf("c", "j", "m", s5Audit, 1, vVal, s5Salt(0)),
		"salt":  types.SealOf("c", "j", "m", s5Audit, 1, vInv, s5Salt(1)),
	} {
		require.NotEqual(t, base, other, "the seal must change with the %s", name)
	}
	require.False(t, types.IsLowerHex(strings.ToUpper(s5Salt(0)), types.VerdictSaltHexLen), "upper case would give one salt two spellings")
	require.False(t, types.IsLowerHex(s5Salt(0)[:63], types.VerdictSaltHexLen))
	_, ok := types.JuryKeyOf("j", types.JuryKind_JURY_KIND_UNSPECIFIED)
	require.False(t, ok, "a vote that does not name its jury is refused")
	k, ok := types.JuryKeyOf("j", s5Redo)
	require.True(t, ok)
	require.Equal(t, keeper.RedoAnchorKeyForTest("j"), k, "the redo jury key is the anchor key the redo draw writes")
	require.False(t, types.VoteIsKnown(types.VerdictVote_VERDICT_VOTE_UNSPECIFIED))
	require.False(t, types.VoteIsKnown(types.VerdictVote(9)))
	require.False(t, types.VoteCounts(vAbs))
	require.False(t, types.VoteCounts(vAbsAns))
}

// Rule: a jury anchored with sealed verdicts armed gets its clock, and its deadline is the end of
// its reveal phase. Twin: unarmed, the epoch 15 deadline and no clock.
func TestS5_TheAuditAnchorOpensASealedRoundAndWaitsForTheRevealPhase(t *testing.T) {
	for _, sealed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sealed=%v", sealed), func(t *testing.T) {
			f := initFixture(t)
			p := keeper.RedundantTestParams()
			p.VerificationMode = 1
			p.AuditSampleBps = 10000
			p.AuditResolveTimeout = 240
			p.SealedVerdicts = sealed
			p.VerdictCommitBlocks = 10
			p.VerdictRevealBlocks = 5
			p.AuditMaxRounds = 1
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			aeFundModule(f)
			for _, id := range []string{"mP", "mJ1", "mJ2", "mJ3", "mJ4"} {
				aeReg(f, t, id, aeStake)
			}
			require.NoError(t, gvSetJob(f, f.ctx, "jA", types.Job{JobId: "jA", State: "open+paid+optimistic", MinerId: "mP", Fee: 100000}))
			require.NoError(t, f.keeper.PendingAudit.Set(f.ctx, collections.Join(int64(6), "jA")))
			require.NoError(t, f.keeper.EndBlock(aeCtx6(f)))
			require.Contains(t, s5State(t, f, "jA"), "disputed", "premise: the audit opened")
			r, err := f.keeper.VerdictRounds.Get(f.ctx, "jA")
			atReveal, hErr := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(21), "jA"))
			require.NoError(t, hErr)
			atTimeout, hErr := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(246), "jA"))
			require.NoError(t, hErr)
			if sealed {
				require.NoError(t, err)
				require.Equal(t, types.VerdictRound{JuryKey: "jA", Round: 1, CommitEnd: 16, RevealEnd: 21, MaxRounds: 1, CommitBlocks: 10, RevealBlocks: 5}, r,
					"the rules of the jury are copied from the params at its anchor")
				require.True(t, atReveal, "the deadline is the end of the reveal phase")
				require.False(t, atTimeout, "and not the audit timeout")
			} else {
				require.Error(t, err, "a jury in the open has no clock")
				require.False(t, atReveal)
				require.True(t, atTimeout, "the epoch 15 deadline")
			}
		})
	}
}

// Rule: a seal is accepted from the seat's operator, on its jury, in the commit phase, once.
func TestS5_SealVerdictRefusesEverythingButOneSealPerSeatInTheCommitPhase(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jS", 5)
	outsider := a59Miner(t, f, "outsider", 1000)
	salt := s5Salt(0)
	good := &types.MsgSealVerdict{Creator: ops[0], JobId: "jS", MinerId: ids[0], Jury: s5Audit, Round: 1,
		Seal: types.SealOf(s5Chain, "jS", ids[0], s5Audit, 1, vInv, salt)}
	mut := func(m func(*types.MsgSealVerdict)) *types.MsgSealVerdict { c := *good; m(&c); return &c }

	for name, tc := range map[string]struct {
		msg *types.MsgSealVerdict
		h   int64
		err error
	}{
		"stranger signs":      {mut(func(m *types.MsgSealVerdict) { m.Creator = ops[1] }), 5, sdkerrors.ErrUnauthorized},
		"unseated miner":      {mut(func(m *types.MsgSealVerdict) { m.MinerId = "outsider"; m.Creator = outsider }), 5, sdkerrors.ErrUnauthorized},
		"unknown miner":       {mut(func(m *types.MsgSealVerdict) { m.MinerId = "nobody" }), 5, sdkerrors.ErrKeyNotFound},
		"jury unspecified":    {mut(func(m *types.MsgSealVerdict) { m.Jury = types.JuryKind_JURY_KIND_UNSPECIFIED }), 5, sdkerrors.ErrInvalidRequest},
		"redo jury not open":  {mut(func(m *types.MsgSealVerdict) { m.Jury = s5Redo }), 5, sdkerrors.ErrInvalidRequest},
		"wrong round":         {mut(func(m *types.MsgSealVerdict) { m.Round = 2 }), 5, sdkerrors.ErrInvalidRequest},
		"seal not hex":        {mut(func(m *types.MsgSealVerdict) { m.Seal = strings.ToUpper(m.Seal) }), 5, sdkerrors.ErrInvalidRequest},
		"seal too short":      {mut(func(m *types.MsgSealVerdict) { m.Seal = m.Seal[:10] }), 5, sdkerrors.ErrInvalidRequest},
		"after commit phase":  {good, 12, sdkerrors.ErrInvalidRequest},
		"job with no jury":    {mut(func(m *types.MsgSealVerdict) { m.JobId = "jNone" }), 5, sdkerrors.ErrInvalidRequest},
		"bad creator address": {mut(func(m *types.MsgSealVerdict) { m.Creator = "x" }), 5, sdkerrors.ErrInvalidAddress},
	} {
		_, err := srv.SealVerdict(s5At(f, tc.h), tc.msg)
		require.ErrorIs(t, err, tc.err, name)
	}
	n := 0
	require.NoError(t, f.keeper.VerdictSeals.Walk(f.ctx, nil, func(collections.Pair[string, string], types.VerdictSeal) (bool, error) { n++; return false, nil }))
	require.Zero(t, n, "a refused seal writes nothing")

	_, err := srv.SealVerdict(s5At(f, 11), good)
	require.NoError(t, err, "the last block of the commit phase accepts a seal")
	again := mut(func(m *types.MsgSealVerdict) { m.Seal = types.SealOf(s5Chain, "jS", ids[0], s5Audit, 1, vVal, salt) })
	_, err = srv.SealVerdict(s5At(f, 11), again)
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "a seal is never replaced")
	got, err := f.keeper.VerdictSeals.Get(f.ctx, collections.Join("jS", ids[0]))
	require.NoError(t, err)
	require.Equal(t, good.Seal, got.Seal)
}

// Rule: a reveal opens its own seal, in the reveal phase, once; an accepted reveal is the seat's
// answer whatever the vote.
func TestS5_RevealVerdictOpensItsOwnSealInTheRevealPhaseAndIsTheAnswer(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jR", 5)
	salt := s5Salt(7)
	require.NoError(t, s5Seal(f, srv, 3, "jR", ids[0], ops[0], vAbs, salt))
	require.NoError(t, f.keeper.MinerMissedDraws.Set(f.ctx, ids[0], 2))
	_, err := srv.SealVerdict(s5At(f, 3), &types.MsgSealVerdict{ // computed for another chain, recorded here
		Creator: ops[2], JobId: "jR", MinerId: ids[2], Jury: s5Audit, Round: 1,
		Seal: types.SealOf("another-chain", "jR", ids[2], s5Audit, 1, vAbs, salt),
	})
	require.NoError(t, err)

	good := &types.MsgRevealVerdict{Creator: ops[0], JobId: "jR", MinerId: ids[0], Jury: s5Audit, Round: 1, Vote: vAbs, Salt: salt}
	mut := func(m func(*types.MsgRevealVerdict)) *types.MsgRevealVerdict { c := *good; m(&c); return &c }
	for name, tc := range map[string]struct {
		msg *types.MsgRevealVerdict
		h   int64
		err error
	}{
		"in the commit phase": {good, 11, sdkerrors.ErrInvalidRequest},
		"after reveal phase":  {good, 17, sdkerrors.ErrInvalidRequest},
		"other vote":          {mut(func(m *types.MsgRevealVerdict) { m.Vote = vVal }), 12, sdkerrors.ErrUnauthorized},
		"other salt":          {mut(func(m *types.MsgRevealVerdict) { m.Salt = s5Salt(8) }), 12, sdkerrors.ErrUnauthorized},
		"upper-case salt":     {mut(func(m *types.MsgRevealVerdict) { m.Salt = strings.ToUpper(salt) }), 12, sdkerrors.ErrInvalidRequest},
		"vote unspecified":    {mut(func(m *types.MsgRevealVerdict) { m.Vote = types.VerdictVote_VERDICT_VOTE_UNSPECIFIED }), 12, sdkerrors.ErrInvalidRequest},
		"wrong round":         {mut(func(m *types.MsgRevealVerdict) { m.Round = 2 }), 12, sdkerrors.ErrInvalidRequest},
		"seat with no seal":   {mut(func(m *types.MsgRevealVerdict) { m.MinerId = ids[1]; m.Creator = ops[1] }), 12, sdkerrors.ErrInvalidRequest},
		"stranger signs":      {mut(func(m *types.MsgRevealVerdict) { m.Creator = ops[1] }), 12, sdkerrors.ErrUnauthorized},
	} {
		_, err := srv.RevealVerdict(s5At(f, tc.h), tc.msg)
		require.ErrorIs(t, err, tc.err, name)
	}
	// A seal made for another chain does not open on this one: the reveal reads the chain id the seal
	// was recorded under, this chain's.
	other := &types.MsgRevealVerdict{Creator: ops[2], JobId: "jR", MinerId: ids[2], Jury: s5Audit, Round: 1, Vote: vAbs, Salt: salt}
	_, err = srv.RevealVerdict(s5At(f, 12), other)
	require.ErrorIs(t, err, sdkerrors.ErrUnauthorized, "the seal is bound to the chain id it was made under")
	has, err := f.keeper.VerdictReveals.Has(f.ctx, collections.Join("jR", ids[2]))
	require.NoError(t, err)
	require.False(t, has, "a refused reveal writes nothing")
	_, err = f.keeper.MinerLastVerdictHeight.Get(f.ctx, ids[2])
	require.Error(t, err, "and dates nothing")

	_, err = srv.RevealVerdict(s5At(f, 16), good)
	require.NoError(t, err, "the last block of the reveal phase accepts a reveal")
	_, err = srv.RevealVerdict(s5At(f, 16), good)
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "a seat reveals once")
	last, err := f.keeper.MinerLastVerdictHeight.Get(f.ctx, ids[0])
	require.NoError(t, err)
	require.Equal(t, uint64(16), last, "an abstention revealed in time is an answer: the judge window is dated")
	require.Equal(t, uint64(2), a59Missed(t, f, ids[0]), "but an abstention clears no missed draw (R172)")
	vital, err := f.keeper.MinerLastCommitHeight.Get(f.ctx, ids[0])
	require.NoError(t, err)
	require.Equal(t, uint64(16), vital, "a seated juror that reveals proves assigned work")
}

// Rule: a sealed jury is tallied on its reveals only; an abstention does not vote. Twin: a jury in
// clear is tallied on its verdict commits, as in epoch 15.
func TestS5_ASealedJuryIsTalliedOnItsRevealsAndAnAbstentionDoesNotVote(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jT", 5)
	for _, id := range ids[:4] {
		aeVerdict(f, t, "jT", id, "0") // verdicts in the open, written past the handler: never read on a sealed jury
	}
	_, _, voters, _, seats := f.keeper.AuditVerdictTallyFullForTest(f.ctx, "jT", "p59-jT")
	require.Zero(t, voters, "a verdict in the open on a sealed jury is not a vote")
	require.Equal(t, 5, seats)

	votes := []types.VerdictVote{vInv, vInv, vInv, vInv, vAbs}
	for i, id := range ids {
		require.NoError(t, s5Seal(f, srv, 2, "jT", id, ops[i], votes[i], s5Salt(i)))
	}
	for i, id := range ids {
		require.NoError(t, s5Reveal(f, srv, 13, "jT", id, ops[i], votes[i], s5Salt(i)))
	}
	cheated, _, voters, invalid, _ := f.keeper.AuditVerdictTallyFullForTest(f.ctx, "jT", "p59-jT")
	require.True(t, cheated)
	require.Equal(t, 4, voters, "the abstention answered and does not vote")
	require.Equal(t, 4, invalid)

	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	require.Contains(t, s5State(t, f, "jT"), "+resolved+clawed+quorum", "four revealed invalid at the bar of 4 slash the primary")

	// Twin: the same verdicts in the open on a jury with no clock are the epoch 15 tally.
	g := initFixture(t)
	gids, _ := a59Audit(t, g, "jC", 5, 999999)
	for _, id := range gids[:4] {
		aeVerdict(g, t, "jC", id, "0")
	}
	cheated, _, voters, _, _ = g.keeper.AuditVerdictTallyFullForTest(g.ctx, "jC", "p59-jC")
	require.True(t, cheated)
	require.Equal(t, 4, voters)
}

// Rule: the EndBlocker tallies a sealed jury only once its reveals can no longer change: a deadline
// inside the phases waits for the end of the reveal phase, and an early close needs every seal opened.
func TestS5_TheDeadlineWaitsUntilTheSealedVotesCanNoLongerChange(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jW", 5)
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(5), "jW")))
	require.NoError(t, f.keeper.EndBlock(s5At(f, 5)))
	require.NotContains(t, s5State(t, f, "jW"), "resolved", "a deadline in the commit phase decides nothing")
	has, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(16), "jW"))
	require.NoError(t, err)
	require.True(t, has, "it waits for the end of the reveal phase")

	for i, id := range ids[:4] {
		require.NoError(t, s5Seal(f, srv, 6, "jW", id, ops[i], vInv, s5Salt(i)))
	}
	for i, id := range ids[:3] {
		require.NoError(t, s5Reveal(f, srv, 12, "jW", id, ops[i], vInv, s5Salt(i)))
	}
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(13), "jW")))
	require.NoError(t, f.keeper.EndBlock(s5At(f, 13)))
	require.NotContains(t, s5State(t, f, "jW"), "resolved", "one seal still closed: the outcome can change")

	require.NoError(t, s5Reveal(f, srv, 14, "jW", ids[3], ops[3], vInv, s5Salt(3)))
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(15), "jW")))
	require.NoError(t, f.keeper.EndBlock(s5At(f, 15)))
	require.Contains(t, s5State(t, f, "jW"), "+resolved+clawed+quorum", "every seal opened after the commit phase: the jury concludes early")
	_, rErr := f.keeper.VerdictRounds.Get(f.ctx, "jW")
	require.Error(t, rErr, "the clock leaves with the seats")
}

// Rule, the case that gives the previous one its meaning: four invalid revealed reach the bar of 4,
// and the fifth seal, still closed, holds a valid with most of the stake. Tallied early, the honest
// primary is slashed; waited for, the stake majority turns and nothing is slashed.
func TestS5_AnUnopenedSealCanReverseAPartialReveal(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jV", 5)
	require.NoError(t, f.keeper.PendingAuditResolve.Remove(f.ctx, collections.Join(int64(16), "jV")))
	heavy, err := f.keeper.Miner.Get(f.ctx, ids[4])
	require.NoError(t, err)
	heavy.Stake = 1_000_000
	require.NoError(t, f.keeper.Miner.Set(f.ctx, ids[4], heavy))
	votes := []types.VerdictVote{vInv, vInv, vInv, vInv, vVal}
	for i, id := range ids {
		require.NoError(t, s5Seal(f, srv, 3, "jV", id, ops[i], votes[i], s5Salt(i)))
	}
	for i, id := range ids[:4] {
		require.NoError(t, s5Reveal(f, srv, 12, "jV", id, ops[i], vInv, s5Salt(i)))
	}
	cheated, _, voters, invalid, _ := f.keeper.AuditVerdictTallyFullForTest(f.ctx, "jV", "p59-jV")
	require.True(t, cheated && voters == 4 && invalid == 4, "premise: the partial reveal alone would slash")
	require.NoError(t, f.keeper.PendingAuditResolve.Set(f.ctx, collections.Join(int64(13), "jV")))
	require.NoError(t, f.keeper.EndBlock(s5At(f, 13)))
	require.NotContains(t, s5State(t, f, "jV"), "resolved", "a closed seal can still reverse the stake majority")
	waits, err := f.keeper.PendingAuditResolve.Has(f.ctx, collections.Join(int64(16), "jV"))
	require.NoError(t, err)
	require.True(t, waits, "the deadline is moved to the end of the reveal phase")
	_, err = srv.AdjudicateDispute(s5At(f, 13), &types.MsgAdjudicateDispute{Creator: ops[0], JobId: "jV"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "nor may a transaction conclude it")

	require.NoError(t, s5Reveal(f, srv, 14, "jV", ids[4], ops[4], vVal, s5Salt(4)))
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	require.NotContains(t, s5State(t, f, "jV"), "clawed", "with every vote open, the stake majority is valid: no slash")
	m, err := f.keeper.Miner.Get(f.ctx, "p59-jV")
	require.NoError(t, err)
	require.Equal(t, uint64(1_000_000), m.Stake, "the honest primary keeps its stake")
}

// Rule: AdjudicateDispute concludes a sealed jury only when it is final, and a transaction in the
// last block of the reveal phase is not final.
func TestS5_AdjudicateDisputeWaitsForAFinalSealedJury(t *testing.T) {
	setup := func(t *testing.T) (*fixture, types.MsgServer, []string, []string, string) {
		f := initFixture(t)
		srv := keeper.NewMsgServerImpl(f.keeper)
		ids, ops := s5Sealed(t, f, "jD", 5)
		disp, err := f.addressCodec.BytesToString(sdk.AccAddress([]byte("disputer_s5_________")))
		require.NoError(t, err)
		job, err := f.keeper.Job.Get(f.ctx, "jD")
		require.NoError(t, err)
		job.Disputer = disp
		require.NoError(t, f.keeper.Job.Set(f.ctx, "jD", job))
		for i, id := range ids {
			require.NoError(t, s5Seal(f, srv, 2, "jD", id, ops[i], vInv, s5Salt(i)))
		}
		return f, srv, ids, ops, disp
	}
	adj := func(f *fixture, srv types.MsgServer, h int64, disp string) error {
		_, err := srv.AdjudicateDispute(s5At(f, h), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jD"})
		return err
	}

	t.Run("one seal closed", func(t *testing.T) {
		f, srv, ids, ops, disp := setup(t)
		require.ErrorIs(t, adj(f, srv, 8, disp), sdkerrors.ErrInvalidRequest, "commit phase")
		for i, id := range ids[:4] {
			require.NoError(t, s5Reveal(f, srv, 12, "jD", id, ops[i], vInv, s5Salt(i)))
		}
		require.ErrorIs(t, adj(f, srv, 13, disp), sdkerrors.ErrInvalidRequest, "one seal still closed")
		require.ErrorIs(t, adj(f, srv, 16, disp), sdkerrors.ErrInvalidRequest, "a reveal may still follow in the last block")
		require.NoError(t, adj(f, srv, 17, disp), "after the reveal phase the four invalid decide")
		require.Contains(t, s5State(t, f, "jD"), "+resolved+adjudicated")
	})
	t.Run("every seal opened", func(t *testing.T) {
		f, srv, ids, ops, disp := setup(t)
		for i, id := range ids {
			require.NoError(t, s5Reveal(f, srv, 12, "jD", id, ops[i], vInv, s5Salt(i)))
		}
		require.NoError(t, adj(f, srv, 12, disp), "every seal opened after the commit phase: final")
	})
}

// Rule: on a sealed jury the answer is the reveal. A verdict in the open is refused by the handler,
// whatever the switch says (the jury was sealed at its anchor); one written past the handler dates
// nothing and is billed at the conclusion; a revealed seat is not billed.
func TestS5_OnASealedJuryTheRevealIsTheAnswerAndAClearVerdictIsNot(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jN", 3)
	p := s5Params(t, f)
	p.SealedVerdicts = false // the switch turned off after the anchor: the jury stays sealed
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	_, err := srv.CreateCommit(s5At(f, 5), &types.MsgCreateCommit{Creator: ops[0], JobId: "jN__verdict__" + ids[0], ResultCommit: "0"})
	require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, "the jury votes sealed: refused even with the switch off")
	aeVerdict(f, t, "jN", ids[0], "0") // planted past the handler
	_, err = f.keeper.MinerLastVerdictHeight.Get(f.ctx, ids[0])
	require.Error(t, err, "a verdict in the open on a sealed jury dates nothing")

	require.NoError(t, s5Seal(f, srv, 5, "jN", ids[1], ops[1], vVal, s5Salt(1)))
	require.NoError(t, s5Reveal(f, srv, 12, "jN", ids[1], ops[1], vVal, s5Salt(1)))
	f.keeper.ClearAuditCommitteeForTest(f.ctx, "jN")
	require.Equal(t, uint64(1), a59Missed(t, f, ids[0]), "the clear verdict is no answer: billed")
	require.Equal(t, uint64(0), a59Missed(t, f, ids[1]), "the revealed seat answered")
	require.Equal(t, uint64(1), a59Missed(t, f, ids[2]), "the mute seat is billed")
}

// Rule: the conclusion purges the seals, the reveals and the clock of both juries.
func TestS5_TheConclusionPurgesTheSealedJury(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jP", 3)
	require.NoError(t, s5Seal(f, srv, 5, "jP", ids[0], ops[0], vVal, s5Salt(0)))
	require.NoError(t, s5Reveal(f, srv, 12, "jP", ids[0], ops[0], vVal, s5Salt(0)))
	redoKey := keeper.RedoAnchorKeyForTest("jP")
	require.NoError(t, f.keeper.VerdictRounds.Set(f.ctx, redoKey, types.VerdictRound{JuryKey: redoKey, Round: 1, CommitEnd: 5, RevealEnd: 9}))
	require.NoError(t, f.keeper.VerdictSeals.Set(f.ctx, collections.Join(redoKey, "x"), types.VerdictSeal{JuryKey: redoKey, MinerId: "x", Round: 1, Seal: strings.Repeat("a", 64)}))
	f.keeper.ClearAuditCommitteeForTest(f.ctx, "jP")
	for _, key := range []string{"jP", redoKey} {
		_, err := f.keeper.VerdictRounds.Get(f.ctx, key)
		require.Error(t, err, "clock of %s", key)
	}
	n := 0
	require.NoError(t, f.keeper.VerdictSeals.Walk(f.ctx, nil, func(collections.Pair[string, string], types.VerdictSeal) (bool, error) { n++; return false, nil }))
	require.NoError(t, f.keeper.VerdictReveals.Walk(f.ctx, nil, func(collections.Pair[string, string], types.VerdictReveal) (bool, error) { n++; return false, nil }))
	require.Zero(t, n)
}

// Rule: an armed switch requires both phases, every phase fits the horizon, and the unwind cannot
// fire while a sealed jury votes.
func TestS5_ParamsRequireBothPhasesWhenSealed(t *testing.T) {
	ok := keeper.RedundantTestParams()
	ok.SealedVerdicts = true
	ok.VerdictCommitBlocks = 120
	ok.VerdictRevealBlocks = 60
	ok.AuditMaxRounds = 1
	keeper.RequireValidButForTheMode(t, ok)
	require.NoError(t, types.DefaultParams().Validate(), "unarmed, zero phases are the default")
	for name, m := range map[string]func(*types.Params){
		"no commit phase":   func(p *types.Params) { p.VerdictCommitBlocks = 0 },
		"no reveal phase":   func(p *types.Params) { p.VerdictRevealBlocks = 0 },
		"commit too long":   func(p *types.Params) { p.VerdictCommitBlocks = 1<<32 + 1 },
		"reveal too long":   func(p *types.Params) { p.VerdictRevealBlocks = 1<<32 + 1 },
		"unwind too early":  func(p *types.Params) { p.AuditUnwindBlocks = 179; p.AuditResolveTimeout = 100 },
		"unarmed, too long": func(p *types.Params) { p.SealedVerdicts = false; p.VerdictRevealBlocks = 1<<32 + 1 },
	} {
		p := ok
		m(&p)
		require.Error(t, keeper.ValidateButForTheMode(p), name)
	}
	p := ok
	p.AuditUnwindBlocks = 180
	p.AuditResolveTimeout = 100
	keeper.RequireValidButForTheMode(t, p, "commit + reveal = unwind is allowed")
}

// Rule: a sealed jury in progress travels through genesis, its clock re-anchored phase by phase; a
// genesis carrying what no handler would accept is refused.
func TestS5_ASealedJuryTravelsThroughGenesis(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jG", 3)
	require.NoError(t, s5Seal(f, srv, 5, "jG", ids[0], ops[0], vInv, s5Salt(0)))
	require.NoError(t, s5Seal(f, srv, 5, "jG", ids[1], ops[1], vVal, s5Salt(1)))
	require.NoError(t, s5Reveal(f, srv, 12, "jG", ids[0], ops[0], vInv, s5Salt(0)))
	gs, err := f.keeper.ExportGenesis(s5At(f, 13))
	require.NoError(t, err)
	require.Len(t, gs.VerdictSeals, 2)
	require.Len(t, gs.VerdictReveals, 1)
	require.Equal(t, []types.VerdictRoundEntry{{JuryKey: "jG", Round: 1, CommitBlocksRemaining: -2, RevealBlocksRemaining: 3, MaxRounds: 1, CommitBlocks: 10, RevealBlocks: 5}}, gs.VerdictRounds,
		"exported in its reveal phase: the commit phase ended 2 blocks ago, 3 blocks of reveal remain")
	// Validated on a genesis that carries only the sealed juries: the fixture's miners have ids that
	// are not derived from their operators, which the full validation refuses for its own reason.
	only := func(s types.GenesisState) types.GenesisState {
		return types.GenesisState{Params: types.DefaultParams(), VerdictSeals: s.VerdictSeals, VerdictReveals: s.VerdictReveals, VerdictRounds: s.VerdictRounds}
	}
	keeper.RequireValidButForTheMode(t, only(*gs))

	g := initFixture(t)
	carried := types.DefaultGenesis()
	carried.VerdictSeals, carried.VerdictReveals, carried.VerdictRounds = gs.VerdictSeals, gs.VerdictReveals, gs.VerdictRounds
	require.NoError(t, g.keeper.InitGenesis(sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(100), *carried))
	r, err := g.keeper.VerdictRounds.Get(g.ctx, "jG")
	require.NoError(t, err)
	require.Equal(t, int64(98), r.CommitEnd)
	require.Equal(t, int64(103), r.RevealEnd, "re-anchored on the import height, still in its reveal phase")
	rv, err := g.keeper.VerdictReveals.Get(g.ctx, collections.Join("jG", ids[0]))
	require.NoError(t, err)
	require.Equal(t, vInv, rv.Vote)

	for name, m := range map[string]func(*types.GenesisState){
		"reveal with no seal":   func(s *types.GenesisState) { s.VerdictReveals[0].MinerId = "ghost"; s.VerdictReveals[0].Round = 0 },
		"seal not lower hex":    func(s *types.GenesisState) { s.VerdictSeals[0].Seal = strings.ToUpper(s.VerdictSeals[0].Seal) },
		"vote unknown":          func(s *types.GenesisState) { s.VerdictReveals[0].Vote = types.VerdictVote(9) },
		"duplicate seal":        func(s *types.GenesisState) { s.VerdictSeals = append(s.VerdictSeals, s.VerdictSeals[0]) },
		"round zero":            func(s *types.GenesisState) { s.VerdictRounds[0].Round = 0 },
		"reveal before commit":  func(s *types.GenesisState) { s.VerdictRounds[0].RevealBlocksRemaining = -5 },
		"reveal round differs":  func(s *types.GenesisState) { s.VerdictReveals[0].Round = 2 },
		"duplicate jury clock":  func(s *types.GenesisState) { s.VerdictRounds = append(s.VerdictRounds, s.VerdictRounds[0]) },
		"seal with empty miner": func(s *types.GenesisState) { s.VerdictSeals[1].MinerId = "" },
	} {
		c := *gs
		c.VerdictSeals = append([]types.VerdictSeal(nil), gs.VerdictSeals...)
		c.VerdictReveals = append([]types.VerdictReveal(nil), gs.VerdictReveals...)
		c.VerdictRounds = append([]types.VerdictRoundEntry(nil), gs.VerdictRounds...)
		m(&c)
		require.Error(t, keeper.ValidateButForTheMode(only(c)), name)
	}
}
