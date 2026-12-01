package keeper_test

// Adversarial review of S5 (sealed juries and judges' pay). Each test states the security property
// it expects; a red test is a finding. Fixtures: s5_sealed_verdicts_test.go, s5_rounds_test.go,
// s5_g90_test.go, adr059_judges_test.go.

import (
	"fmt"
	"testing"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// R1. Property, as the owner decided it (R172): abstentions that sink the bar unwind the audit, but G90
// pays nothing from the Reserve, and an abstention clears none of the abstainer's missed draws. The
// abstention stays free and unpaid. Nine seats, bar 6: five honest seats reveal valid, four seats
// reveal abstain, each with one missed draw counted before.
func TestReviewS5_R1_AbstentionSinksTheBarForFree(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops, _ := s5Rounds(t, f, "jA", 9, 3, 2)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.UnwoundHonestPayBps = 5000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	votes := []types.VerdictVote{vVal, vVal, vVal, vVal, vVal, vAbs, vAbs, vAbs, vAbs}
	for i, v := range votes {
		require.NoError(t, s5SealR(f, srv, 3, "jA", ids[i], ops[i], 1, v, s5Salt(i)))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
	r, err := f.keeper.VerdictRounds.Get(f.ctx, "jA")
	require.NoError(t, err)
	t.Logf("after the commit phase: round %d (every seat sealed, so no replacement)", r.Round)
	for _, id := range ids[5:] {
		require.NoError(t, f.keeper.MinerMissedDraws.Set(f.ctx, id, 1))
	}
	for i, v := range votes {
		require.NoError(t, s5RevealR(f, srv, 12, "jA", ids[i], ops[i], 1, v, s5Salt(i)))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 16)))
	state := s5State(t, f, "jA")
	due, _ := f.keeper.UnwoundHonestDue.Get(f.ctx, "p59-jA")
	var missed uint64
	for _, id := range ids[5:] {
		missed += a59Missed(t, f, id)
	}
	t.Logf("state=%s G90 due=%d missed draws of the four abstainers=%d", state, due, missed)
	require.Contains(t, state, "+resolved+unwound", "premise: five valid of nine is below the bar of six")
	require.Zero(t, due, "four abstentions sank the bar: G90 pays nothing from the Reserve")
	require.Equal(t, uint64(4), missed, "an abstention clears no missed draw already counted")
}

// R2. Property: once a vote of a jury is public, no replacement round opens for it (audit_round.go:
// "a round never opens after a reveal"). The commit-phase pass drains at auditMaxPerBlock entries per
// block; an overflow at the commit end delays the close past the first reveal.
func TestReviewS5_R2_AReplacementRoundOpensAfterAReveal(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops, spares := s5Rounds(t, f, "jD", 5, 4, 2)
	for i := 0; i < 2; i++ { // two seals of five: below the bar of 4
		require.NoError(t, s5SealR(f, srv, 3, "jD", ids[i], ops[i], 1, vInv, s5Salt(i)))
	}
	// 200 other juries end their commit phase at the same height (audit or redo juries, or rounds that
	// landed there); their keys sort before "jD".
	for i := 0; i < 200; i++ {
		require.NoError(t, f.keeper.PendingVerdictPhase.Set(f.ctx, collections.Join(int64(11), fmt.Sprintf("a%03d", i))))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
	r, err := f.keeper.VerdictRounds.Get(f.ctx, "jD")
	require.NoError(t, err)
	require.Equal(t, uint64(1), r.Round, "premise: the close of jD did not fit in block 11")
	// Block 12 is in the reveal phase of round 1: a seat opens its vote, which is now public.
	require.NoError(t, s5RevealR(f, srv, 12, "jD", ids[0], ops[0], 1, vInv, s5Salt(0)))
	require.NoError(t, f.keeper.EndBlock(s5At(f, 12)))
	r, err = f.keeper.VerdictRounds.Get(f.ctx, "jD")
	require.NoError(t, err)
	seats := s5Seats(t, f, "jD")
	var sealedFresh int
	for _, id := range seats {
		if op, ok := spares[id]; ok && s5SealR(f, srv, 13, "jD", id, op, r.Round, vInv, s5Salt(50)) == nil {
			sealedFresh++
		}
	}
	t.Logf("round=%d commit_end=%d, replacements that sealed after seeing the reveal: %d", r.Round, r.CommitEnd, sealedFresh)
	require.Equal(t, uint64(1), r.Round, "a replacement round opened at block 12 after a vote was revealed at block 12")
}

// R3. Property: a sealed vote made before a genesis export can be opened after the import. A
// re-deployment by export and import under a new chain id leaves every seal of every jury in flight
// unopenable, because SealOf binds the chain id read at reveal time.
func TestReviewS5_R3_SealsDieWithTheChainID(t *testing.T) {
	for _, chain := range []string{s5Chain, "dendra-s5-next"} {
		t.Run(chain, func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			ids, ops := s5Sealed(t, f, "jG", 3)
			require.NoError(t, s5Seal(f, srv, 5, "jG", ids[0], ops[0], vVal, s5Salt(0)))
			gs, err := f.keeper.ExportGenesis(s5At(f, 13))
			require.NoError(t, err)

			g := initFixture(t)
			carried := types.DefaultGenesis()
			carried.VerdictSeals, carried.VerdictReveals, carried.VerdictRounds = gs.VerdictSeals, gs.VerdictReveals, gs.VerdictRounds
			require.NoError(t, g.keeper.InitGenesis(sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(100), *carried))
			m, err := f.keeper.Miner.Get(f.ctx, ids[0])
			require.NoError(t, err)
			require.NoError(t, g.keeper.Miner.Set(g.ctx, ids[0], m))

			gsrv := keeper.NewMsgServerImpl(g.keeper)
			ctx := sdk.UnwrapSDKContext(g.ctx).WithBlockHeight(101).WithChainID(chain)
			_, err = gsrv.RevealVerdict(ctx, &types.MsgRevealVerdict{
				Creator: ops[0], JobId: "jG", MinerId: ids[0], Jury: s5Audit, Round: 1, Vote: vVal, Salt: s5Salt(0),
			})
			require.NoError(t, err, "the seal made on %s before the export must open after the import on %s", s5Chain, chain)
		})
	}
}

// R4. Property: the primary takes no seat on the jury that judges it through a second identity that
// the chain itself links to it. A miner whose payee is the primary's operator is paid where the
// primary is paid (keeper/payee.go::PayeeOf), and G90 already reads the payee as the primary's
// identity (judge_pay.go::unwoundHonestDue); the draw excludes by operator only.
func TestReviewS5_R4_APayeeLinkedIdentitySitsOnThePrimarysJury(t *testing.T) {
	for _, link := range []string{"operator", "payee"} {
		t.Run(link, func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			ids, ops, _ := s5Rounds(t, f, "jP", 5, 0, 2)
			alt := "x59-jP-alt"
			a59Miner(t, f, alt, 1000)
			a59Declare(t, f, 1, alt)
			primaryOp := s5Operator(t, f, "p59-jP")
			m, err := f.keeper.Miner.Get(f.ctx, alt)
			require.NoError(t, err)
			if link == "operator" {
				m.Operator = primaryOp
			} else {
				m.PayoutAddress = primaryOp
			}
			require.NoError(t, f.keeper.Miner.Set(f.ctx, alt, m))
			for i := 0; i < 2; i++ {
				require.NoError(t, s5SealR(f, srv, 3, "jP", ids[i], ops[i], 1, vInv, s5Salt(i)))
			}
			require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
			require.NotContains(t, s5Seats(t, f, "jP"), alt, "a miner linked to the primary by its %s took a replacement seat", link)
		})
	}
}

// R7. Property: a replacement round keeps the denominator a full jury (audit_round.go::closeCommitPhase:
// "Replacing them instead keeps the denominator a full jury"). When fewer free candidates remain than
// mute seats, the mute seats leave and only some are replaced: the jury shrinks and its bar with it.
// Nine seats, bar 6; four seats seal invalid on an honest job, five are mute, one free candidate.
func TestReviewS5_R7_APartialReplacementShrinksTheJury(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops, spares := s5Rounds(t, f, "jS", 9, 1, 2)
	for i := 0; i < 4; i++ {
		require.NoError(t, s5SealR(f, srv, 3, "jS", ids[i], ops[i], 1, vInv, s5Salt(i)))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))
	seats := s5Seats(t, f, "jS")
	for _, id := range seats {
		if op, ok := spares[id]; ok {
			require.NoError(t, s5SealR(f, srv, 13, "jS", id, op, 2, vVal, s5Salt(60)))
			require.NoError(t, s5RevealR(f, srv, 22, "jS", id, op, 2, vVal, s5Salt(60)))
		}
	}
	for i := 0; i < 4; i++ {
		require.NoError(t, s5RevealR(f, srv, 22, "jS", ids[i], ops[i], 1, vInv, s5Salt(i)))
	}
	require.NoError(t, f.keeper.EndBlock(s5At(f, 26)))
	state := s5State(t, f, "jS")
	t.Logf("seats after the replacement: %d of 9, state=%s", len(seats), state)
	require.NotContains(t, state, "+clawed", "four seats of nine, below the bar of six the jury was drawn with, slashed the primary once the jury shrank to %d", len(seats))
}

// R5. Property: a jury anchored in the open keeps its rules to the end (audit_round.go: "a jury opened
// unsealed keeps the epoch 15 rules to the end, whatever governance does in between"). CreateCommit
// reads the live switch, so arming sealed_verdicts silences every open jury in flight: its verdicts
// in the open are refused, and it has no clock for a seal.
func TestReviewS5_R5_ArmingSealedVerdictsSilencesOpenJuries(t *testing.T) {
	for _, armed := range []bool{false, true} {
		t.Run(fmt.Sprintf("armed_after_anchor=%v", armed), func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			ids, ops := a59Audit(t, f, "jT", 5, 999999) // anchored in the open: no VerdictRounds entry
			if armed {
				s5Params(t, f)
			}
			_, sealErr := srv.SealVerdict(s5At(f, 3), &types.MsgSealVerdict{
				Creator: ops[0], JobId: "jT", MinerId: ids[0], Jury: s5Audit, Round: 1,
				Seal: types.SealOf(s5Chain, "jT", ids[0], s5Audit, 1, vInv, s5Salt(0)),
			})
			_, err := srv.CreateCommit(s5At(f, 3), &types.MsgCreateCommit{Creator: ops[0], JobId: "jT__verdict__" + ids[0], ResultCommit: "0"})
			t.Logf("seal refused: %v", sealErr)
			require.NoError(t, err, "an open jury anchored before the switch can no longer vote in the open, and cannot seal either")
		})
	}
}
