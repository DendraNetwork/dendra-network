package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Consensus epoch 16, wave 4: G90, the honest primary of an unwound audit (R166: 5000 points of the
// retained part, from the Reserve). Fixtures in s5_sealed_verdicts_test.go.

// s5G90 runs a sealed audit of nine seats (bar 6) whose seats vote `votes` in order, the others
// silent, to the end of its reveal phase, with G90 at `bps`. `mut` adjusts the job before the vote.
// It returns the due recorded for the primary (0 when none).
func s5G90(t *testing.T, votes []types.VerdictVote, bps uint64, mut func(*fixture, *types.Job)) (uint64, string) {
	t.Helper()
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jH", 9)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.UnwoundHonestPayBps = bps
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	if mut != nil {
		job, err := f.keeper.Job.Get(f.ctx, "jH")
		require.NoError(t, err)
		mut(f, &job)
		require.NoError(t, f.keeper.Job.Set(f.ctx, "jH", job))
	}
	for i, v := range votes {
		require.NoError(t, s5Seal(f, srv, 3, "jH", ids[i], ops[i], v, s5Salt(i)))
		require.NoError(t, s5Reveal(f, srv, 12, "jH", ids[i], ops[i], v, s5Salt(i)))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	state := s5State(t, f, "jH")
	due, err := f.keeper.UnwoundHonestDue.Get(f.ctx, "p59-jH")
	if err != nil {
		return 0, state
	}
	return due, state
}

func s5Votes(vs ...types.VerdictVote) []types.VerdictVote { return vs }

// Rule: four valid of nine seats, none invalid, none ABSTAIN_ANSWER, a client who is not the miner:
// the retention is unwound to the client and the primary is owed half of it.
func TestS5_G90PaysTheHonestPrimaryOfAnUnwoundAudit(t *testing.T) {
	due, state := s5G90(t, s5Votes(vVal, vVal, vVal, vVal, vAbs), 5000, nil)
	require.Contains(t, state, "+resolved+unwound", "premise: four valid of nine is below the bar of six")
	require.Equal(t, uint64(35000), due, "half of the 70000 retained")
}

// Rule: each condition alone withholds the payment.
func TestS5_G90IsWithheldUnlessEveryConditionHolds(t *testing.T) {
	for name, tc := range map[string]struct {
		votes []types.VerdictVote
		bps   uint64
		mut   func(*fixture, *types.Job)
	}{
		"three valid only":   {s5Votes(vVal, vVal, vVal), 5000, nil},
		"one invalid":        {s5Votes(vVal, vVal, vVal, vVal, vInv), 5000, nil},
		"one abstain-answer": {s5Votes(vVal, vVal, vVal, vVal, vAbsAns), 5000, nil},
		"switch at 0":        {s5Votes(vVal, vVal, vVal, vVal), 0, nil},
		// The payee is set elsewhere, so that this case reads the operator and only the operator.
		"client is operator": {s5Votes(vVal, vVal, vVal, vVal), 5000, func(f *fixture, j *types.Job) {
			s5SetPayee(t, f, j.MinerId, ssAddr20(t, f, "s5-elsewhere"))
			j.Client = s5Operator(t, f, j.MinerId)
		}},
		"client is the payee": {s5Votes(vVal, vVal, vVal, vVal), 5000, func(f *fixture, j *types.Job) { s5SetPayee(t, f, j.MinerId, j.Client) }},
	} {
		t.Run(name, func(t *testing.T) {
			due, state := s5G90(t, tc.votes, tc.bps, tc.mut)
			require.Contains(t, state, "+resolved+unwound", "premise: the audit is unwound")
			require.Zero(t, due)
		})
	}
	// A jury in the open unwound by age is the epoch 15 unwind: no G90.
	f := initFixture(t)
	ids, _ := a59Audit(t, f, "jOld", 9, 999999)
	for _, id := range ids[:4] {
		aeVerdict(f, t, "jOld", id, "x")
	}
	p := unwParams(500)
	p.UnwoundHonestPayBps = 5000
	require.True(t, f.keeper.UnwindStrandedRetentionForTest(f.ctx, 100001, "jOld", p))
	_, err := f.keeper.UnwoundHonestDue.Get(f.ctx, "p59-jOld")
	require.Error(t, err, "no G90 outside a closed sealed jury")
}

// Rule: G90 belongs to the unwind of a closed sealed jury only. Driven on the unwind by age of a sealed
// jury whose reveals would qualify (no shipped path reaches it today: a sealed jury is unwound closed),
// so that a future caller cannot pay G90 through the age gate.
func TestS5_G90IsNotPaidByTheUnwindByAge(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops := s5Sealed(t, f, "jAge", 9)
	for i, id := range ids[:4] {
		require.NoError(t, s5Seal(f, srv, 3, "jAge", id, ops[i], vVal, s5Salt(i)))
		require.NoError(t, s5Reveal(f, srv, 12, "jAge", id, ops[i], vVal, s5Salt(i)))
	}
	p := unwParams(500)
	p.UnwoundHonestPayBps = 5000
	require.True(t, f.keeper.UnwindStrandedRetentionForTest(f.ctx, 100001, "jAge", p), "premise: unwound by age")
	_, err := f.keeper.UnwoundHonestDue.Get(f.ctx, "p59-jAge")
	require.Error(t, err, "the age gate pays no G90, whatever the reveals")
}

func s5Operator(t *testing.T, f *fixture, id string) string {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	return m.Operator
}

func s5SetPayee(t *testing.T, f *fixture, id, payee string) {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	m.PayoutAddress = payee
	require.NoError(t, f.keeper.Miner.Set(f.ctx, id, m))
}

// Rule: the epoch reads the dues at the payee and forgets them; a departed miner is paid nothing.
func TestS5_TakeUnwoundDuesPaysThePayeeAndForgets(t *testing.T) {
	f := initFixture(t)
	a59Miner(t, f, "mH", 1000)
	payee := ssAddr20(t, f, "s5-payee")
	s5SetPayee(t, f, "mH", payee)
	require.NoError(t, f.keeper.UnwoundHonestDue.Set(f.ctx, "mH", 35000))
	require.NoError(t, f.keeper.UnwoundHonestDue.Set(f.ctx, "gone", 1000))
	got, err := f.keeper.TakeUnwoundDues(f.ctx)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, payee, got[0].Payee.String(), "paid at the payee, not the operator")
	require.Equal(t, uint64(35000), got[0].Amount)
	again, err := f.keeper.TakeUnwoundDues(f.ctx)
	require.NoError(t, err)
	require.Empty(t, again)
}

// Rule: a due travels through genesis, a zero due is refused, the rate is bounded.
func TestS5_G90TravelsAndIsBounded(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.UnwoundHonestDue.Set(f.ctx, "mH", 35000))
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Equal(t, []types.Uint64Entry{{Key: "mH", Value: 35000}}, gs.UnwoundHonestDue)
	g := initFixture(t)
	carried := types.DefaultGenesis()
	carried.UnwoundHonestDue = gs.UnwoundHonestDue
	require.NoError(t, g.keeper.InitGenesis(g.ctx, *carried))
	v, err := g.keeper.UnwoundHonestDue.Get(g.ctx, "mH")
	require.NoError(t, err)
	require.Equal(t, uint64(35000), v)
	carried.UnwoundHonestDue = []types.Uint64Entry{{Key: "mH", Value: 0}}
	require.Error(t, keeper.ValidateButForTheMode(carried))

	p := keeper.RedundantTestParams()
	p.UnwoundHonestPayBps = 10001
	require.Error(t, keeper.ValidateButForTheMode(p))
	p.UnwoundHonestPayBps = 10000
	keeper.RequireValidButForTheMode(t, p)
}
