package keeper_test

import (
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Judge rule 1 (judge_rules.go): a mute seat on a sealed audit jury counts when the last commit phase it was
// summoned to ends. Each case runs twice: with the rules off, the state of every epoch 16 chain, where it pins
// the epoch 16 behaviour; armed, where it pins the rule. Clock of the s5 fixtures: anchored at 1, commit up to
// 11, reveal up to 16; a second round commits up to 21 and reveals up to 26.

// jruArm arms the judge rules from height 0, as the migration of the epoch that ships them does at its height.
func jruArm(t *testing.T, f *fixture) {
	t.Helper()
	require.NoError(t, keeper.NewMigrator(f.keeper).ArmJudgeRules(sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(0)))
}

func jruModes(t *testing.T, run func(t *testing.T, f *fixture, armed bool)) {
	for _, armed := range []bool{false, true} {
		t.Run(fmt.Sprintf("armed=%v", armed), func(t *testing.T) {
			f := initFixture(t)
			if armed {
				jruArm(t, f)
			}
			run(t, f, armed)
		})
	}
}

func jruCount(armed bool) uint64 {
	if armed {
		return 1
	}
	return 0
}

func jruRound(t *testing.T, f *fixture, jobId string) types.VerdictRound {
	t.Helper()
	r, err := f.keeper.VerdictRounds.Get(f.ctx, jobId)
	require.NoError(t, err)
	return r
}

// The case of the audit (8/12 on the mainnet): below the bar, no free candidate, so no replacement, and on
// epoch 16 nobody billed until the conclusion. Armed, the three seats without a seal count at the commit end;
// the conclusion counts the seal never revealed, and does not count the three again.
func TestJudgeRulesBillMuteSeatsWhenNoReplacementIsFree(t *testing.T) {
	jruModes(t, func(t *testing.T, f *fixture, armed bool) {
		srv := keeper.NewMsgServerImpl(f.keeper)
		ids, ops, _ := s5Rounds(t, f, "jM", 5, 0, 2)
		for i := 0; i < 2; i++ {
			require.NoError(t, s5SealR(f, srv, 3, "jM", ids[i], ops[i], 1, vInv, s5Salt(i)))
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
		require.Equal(t, ids, s5Seats(t, f, "jM"), "no free candidate: nobody is replaced")
		r := jruRound(t, f, "jM")
		require.Equal(t, uint64(1), r.Round)
		require.Equal(t, armed, r.MuteBilled)
		for _, id := range ids[:2] {
			require.Zero(t, a59Missed(t, f, id), "%s sealed: not mute", id)
		}
		for _, id := range ids[2:] {
			require.Equal(t, jruCount(armed), a59Missed(t, f, id), "%s at the commit end", id)
		}

		require.NoError(t, s5RevealR(f, srv, 12, "jM", ids[0], ops[0], 1, vInv, s5Salt(0)))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
		require.Contains(t, s5State(t, f, "jM"), "+resolved", "the conclusion ran")
		require.Zero(t, a59Missed(t, f, ids[0]), "it revealed")
		require.Equal(t, uint64(1), a59Missed(t, f, ids[1]), "a seal never revealed counts at the conclusion")
		for _, id := range ids[2:] {
			require.Equal(t, uint64(1), a59Missed(t, f, id), "%s: one missed draw per audit, whenever it is counted", id)
		}
	})
}

// The pass leaves alone what the conclusion leaves alone, or what is not its own: a stale appointment, a
// resolved job, a job whose verdicts the chain refuses, a round it billed already, a redo jury, a seat that
// answered on the redo jury. Each case drives the pass directly on a one-round audit jury of four mute seats,
// after a control that it bills.
func TestJudgeRulesBillNothingWhereTheyMustNot(t *testing.T) {
	setup := func(t *testing.T) (*fixture, []string) {
		f := initFixture(t)
		jruArm(t, f)
		ids, _, _ := s5Rounds(t, f, "jS", 4, 0, 1)
		return f, ids
	}
	billed := func(t *testing.T, f *fixture, ids []string, want uint64) {
		t.Helper()
		for _, id := range ids {
			require.Equal(t, want, a59Missed(t, f, id), id)
		}
		require.Equal(t, want > 0, jruRound(t, f, "jS").MuteBilled)
	}
	t.Run("control, then a second pass", func(t *testing.T) {
		f, ids := setup(t)
		require.NoError(t, f.keeper.BillMuteSeatsAtCommitEndForTest(s5At(f, 11), 11, "jS"))
		billed(t, f, ids, 1)
		require.NoError(t, f.keeper.BillMuteSeatsAtCommitEndForTest(s5At(f, 11), 11, "jS"))
		billed(t, f, ids, 1)
	})
	t.Run("stale appointment", func(t *testing.T) {
		f, ids := setup(t)
		require.NoError(t, f.keeper.BillMuteSeatsAtCommitEndForTest(s5At(f, 11), 9, "jS"))
		billed(t, f, ids, 0)
	})
	t.Run("resolved job", func(t *testing.T) {
		f, ids := setup(t)
		job, err := f.keeper.Job.Get(f.ctx, "jS")
		require.NoError(t, err)
		job.State += "+resolved"
		require.NoError(t, f.keeper.Job.Set(f.ctx, "jS", job))
		require.NoError(t, f.keeper.BillMuteSeatsAtCommitEndForTest(s5At(f, 11), 11, "jS"))
		billed(t, f, ids, 0)
	})
	t.Run("verdicts refused", func(t *testing.T) {
		f, ids := setup(t)
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		p.EnforceModelRegistry = true // and the job names no judge model
		require.NoError(t, f.keeper.Params.Set(f.ctx, p))
		require.NoError(t, f.keeper.BillMuteSeatsAtCommitEndForTest(s5At(f, 11), 11, "jS"))
		billed(t, f, ids, 0)
	})
	t.Run("redo jury", func(t *testing.T) {
		f, ids := setup(t)
		redo := keeper.RedoAnchorKeyForTest("jS")
		require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, redo, ids[0]+","+ids[1]))
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		_, err = f.keeper.OpenSealedRoundForTest(f.ctx, redo, 1, p)
		require.NoError(t, err)
		booked, err := f.keeper.PendingVerdictPhase.Has(f.ctx, collections.Join(int64(11), redo))
		require.NoError(t, err)
		require.False(t, booked, "the last commit phase of a redo jury is not booked, even armed")
		require.NoError(t, f.keeper.BillMuteSeatsAtCommitEndForTest(s5At(f, 11), 11, redo))
		billed(t, f, ids, 0)
		r, err := f.keeper.VerdictRounds.Get(f.ctx, redo)
		require.NoError(t, err)
		require.False(t, r.MuteBilled)
	})
	t.Run("an answer on the redo jury before the end", func(t *testing.T) {
		f, ids := setup(t)
		redo := keeper.RedoAnchorKeyForTest("jS")
		require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, redo, ids[0]))
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		_, err = f.keeper.OpenSealedRoundForTest(f.ctx, redo, 1, p)
		require.NoError(t, err)
		require.NoError(t, f.keeper.VerdictReveals.Set(f.ctx, collections.Join(redo, ids[0]),
			types.VerdictReveal{JuryKey: redo, MinerId: ids[0], Round: 1}))
		require.NoError(t, f.keeper.BillMuteSeatsAtCommitEndForTest(s5At(f, 11), 11, "jS"))
		require.Zero(t, a59Missed(t, f, ids[0]), "it answered on the redo jury: not mute, as at the conclusion")
		for _, id := range ids[1:] {
			require.Equal(t, uint64(1), a59Missed(t, f, id), id)
		}
	})
}

// The last round of an audit jury is booked when armed, so its mute seats count at its commit end even when
// the seals reach the bar. With the rules off, a one-round jury books nothing, as on epoch 16.
func TestJudgeRulesBookTheLastCommitPhaseAndBillItsMuteSeatsAtTheBar(t *testing.T) {
	jruModes(t, func(t *testing.T, f *fixture, armed bool) {
		srv := keeper.NewMsgServerImpl(f.keeper)
		ids, ops, _ := s5Rounds(t, f, "jL", 5, 4, 1)
		booked, err := f.keeper.PendingVerdictPhase.Has(f.ctx, collections.Join(int64(11), "jL"))
		require.NoError(t, err)
		require.Equal(t, armed, booked)
		for i := 0; i < 4; i++ { // four seals of five: the bar
			require.NoError(t, s5SealR(f, srv, 3, "jL", ids[i], ops[i], 1, vVal, s5Salt(i)))
		}
		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
		require.Equal(t, ids, s5Seats(t, f, "jL"), "the last round is never replaced")
		require.Equal(t, jruCount(armed), a59Missed(t, f, ids[4]))
		for _, id := range ids[:4] {
			require.Zero(t, a59Missed(t, f, id))
		}
	})
}

// A seat left in place by a short replacement round is summoned again: it counts at the end of the next
// commit phase if it is still mute, not at the first, and once. The replaced seat counts when it leaves, in
// both modes, as on epoch 16; the replacement that stays mute counts like any seat.
func TestJudgeRulesBillTheSeatsAReplacementRoundKeptAtItsOwnEnd(t *testing.T) {
	jruModes(t, func(t *testing.T, f *fixture, armed bool) {
		srv := keeper.NewMsgServerImpl(f.keeper)
		ids, ops, _ := s5Rounds(t, f, "jP", 5, 1, 2)
		require.NoError(t, s5SealR(f, srv, 3, "jP", ids[0], ops[0], 1, vInv, s5Salt(0)))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
		seats := s5Seats(t, f, "jP")
		require.Equal(t, append(append([]string{}, ids[0]), ids[2:]...), seats[:4], "one spare: the first mute seat leaves")
		fresh := seats[4]
		require.Equal(t, uint64(1), a59Missed(t, f, ids[1]), "the replaced seat counts when it leaves")
		for _, id := range ids[2:] {
			require.Zero(t, a59Missed(t, f, id), "%s is summoned again in round 2", id)
		}
		r := jruRound(t, f, "jP")
		require.Equal(t, uint64(2), r.Round)
		require.False(t, r.MuteBilled)
		booked, err := f.keeper.PendingVerdictPhase.Has(f.ctx, collections.Join(int64(21), "jP"))
		require.NoError(t, err)
		require.Equal(t, armed, booked, "round 2 is the last: booked only under the rules")

		require.NoError(t, f.keeper.EndBlock(s5At(f, 21)))
		for _, id := range append(append([]string{}, ids[2:]...), fresh) {
			require.Equal(t, jruCount(armed), a59Missed(t, f, id), "%s at the end of round 2", id)
		}
		require.Equal(t, armed, jruRound(t, f, "jP").MuteBilled)

		require.NoError(t, s5RevealR(f, srv, 22, "jP", ids[0], ops[0], 1, vInv, s5Salt(0)))
		require.NoError(t, f.keeper.EndBlock(s5At(f, 26)))
		require.Contains(t, s5State(t, f, "jP"), "+resolved")
		for _, id := range append(append([]string{}, ids[1:]...), fresh) {
			require.Equal(t, uint64(1), a59Missed(t, f, id), "%s: once per audit", id)
		}
	})
}

// The property the rule buys: a judge that seals nothing on three juries is excluded when their commit phases
// end, before any of them concludes. With the rules off it reads 0 and stays a candidate: the mainnet's 17 seats.
func TestJudgeRulesExcludeAMuteJudgeBeforeAnyConclusion(t *testing.T) {
	jruModes(t, func(t *testing.T, f *fixture, armed bool) {
		const mute = "mMute"
		jobs := []string{"jW1", "jW2", "jW3"}
		require.Equal(t, len(jobs), int(keeper.JudgeMissedDrawsMaxForTest), "premise: as many juries as the compiled cap")
		for _, job := range jobs {
			s5Rounds(t, f, job, 4, 0, 1)
		}
		a59Miner(t, f, mute, 1000)
		a59Declare(t, f, 1, mute)
		for _, job := range jobs {
			raw, err := f.keeper.AuditCommittee.Get(f.ctx, job)
			require.NoError(t, err)
			require.NoError(t, f.keeper.AuditCommittee.Set(f.ctx, job, raw+","+mute))
		}
		p, err := f.keeper.Params.Get(f.ctx)
		require.NoError(t, err)
		p.JudgeMissedDrawsMax = 0 // the compiled cap
		require.NoError(t, f.keeper.Params.Set(f.ctx, p))
		require.True(t, f.keeper.EligibleAsJudgeAtForTest(s5At(f, 10), mute, 10, p), "premise: a candidate before")

		require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
		for _, job := range jobs {
			require.NotContains(t, s5State(t, f, job), "resolved", "no audit has concluded")
		}
		want := uint64(0)
		if armed {
			want = uint64(len(jobs))
		}
		require.Equal(t, want, a59Missed(t, f, mute))
		require.Equal(t, !armed, f.keeper.EligibleAsJudgeAtForTest(s5At(f, 12), mute, 12, p))
	})
}

// The conclusion can run in a transaction (AdjudicateDispute, ResolveDispute), whose gas is hashed into the
// block results. With the rules off, the count costs what it cost on epoch 16, to the unit: the marker is read
// on a meter of its own and nothing else is read. The figure is the one measured on the base 57ba7264b.
func TestJudgeRulesOffLeaveTheGasOfTheConclusionUnchanged(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops, _ := s5Rounds(t, f, "jG", 5, 0, 1)
	require.NoError(t, s5SealR(f, srv, 3, "jG", ids[0], ops[0], 1, vInv, s5Salt(0)))
	require.NoError(t, s5SealR(f, srv, 3, "jG", ids[1], ops[1], 1, vInv, s5Salt(1)))
	require.NoError(t, s5RevealR(f, srv, 12, "jG", ids[0], ops[0], 1, vInv, s5Salt(0)))
	ctx := s5At(f, 13).WithGasMeter(storetypes.NewGasMeter(10_000_000))
	f.keeper.RecordMissedDrawsForTest(ctx, "jG")
	t.Logf("gas of the count: %d", ctx.GasMeter().GasConsumed())
	require.Equal(t, jruEpoch16CountGas, ctx.GasMeter().GasConsumed())
	for _, id := range ids[1:] {
		require.Equal(t, uint64(1), a59Missed(t, f, id), "the count ran: %s", id)
	}
}

const jruEpoch16CountGas = uint64(59668)

// The rules and the round's flag travel: an export of a chain that applied them arms them on import, from its
// first block, and keeps each jury's flag; an export of an epoch 16 chain leaves them off. The marker armed
// at a future height is not yet applied, so it is exported off.
func TestJudgeRulesTravelThroughGenesis(t *testing.T) {
	jruModes(t, func(t *testing.T, f *fixture, armed bool) {
		s5Rounds(t, f, "jT", 3, 0, 1)
		r := jruRound(t, f, "jT")
		r.MuteBilled = armed
		require.NoError(t, f.keeper.VerdictRounds.Set(f.ctx, "jT", r))
		gs, err := f.keeper.ExportGenesis(s5At(f, 4))
		require.NoError(t, err)
		require.Equal(t, armed, gs.JudgeRulesActive)
		require.Len(t, gs.VerdictRounds, 1)
		require.Equal(t, armed, gs.VerdictRounds[0].MuteBilled)

		g := initFixture(t)
		carried := types.DefaultGenesis()
		carried.VerdictRounds, carried.JudgeRulesActive = gs.VerdictRounds, gs.JudgeRulesActive
		require.NoError(t, g.keeper.InitGenesis(sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(50), *carried))
		active, err := g.keeper.JudgeRulesActiveForTest(s5At(g, 50))
		require.NoError(t, err)
		require.Equal(t, armed, active)
		require.Equal(t, armed, jruRound(t, g, "jT").MuteBilled)
	})

	f := initFixture(t)
	require.NoError(t, keeper.NewMigrator(f.keeper).ArmJudgeRules(s5At(f, 100)))
	for h, want := range map[int64]bool{99: false, 100: true, 101: true} {
		active, err := f.keeper.JudgeRulesActiveForTest(s5At(f, h))
		require.NoError(t, err)
		require.Equal(t, want, active, "height %d against a marker at 100", h)
	}
	gs, err := f.keeper.ExportGenesis(s5At(f, 99))
	require.NoError(t, err)
	require.False(t, gs.JudgeRulesActive, "not applied yet at the export height")
}

// The marker is read on a meter of its own: reading it costs a transaction nothing, armed or not.
func TestJudgeRulesMarkerCostsNoGas(t *testing.T) {
	jruModes(t, func(t *testing.T, f *fixture, armed bool) {
		ctx := s5At(f, 5).WithGasMeter(storetypes.NewGasMeter(1_000_000))
		active, err := f.keeper.JudgeRulesActiveForTest(ctx)
		require.NoError(t, err)
		require.Equal(t, armed, active)
		require.Zero(t, ctx.GasMeter().GasConsumed())
	})
}
