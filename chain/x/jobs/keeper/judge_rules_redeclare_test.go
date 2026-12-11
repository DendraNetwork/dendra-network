package keeper_test

import (
	"context"
	"fmt"
	"testing"

	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Judge rule 2 (judge_rules.go::freeRedeclaration): a judge the draws skip declares again for free, at most once
// per emission epoch. Epochs of 100 blocks in these cases, closed at the multiples of 100 as x/emission closes
// them: (0, 100] is epoch 1. The judge "mF" holds three missed draws, the cap, and declared last at height 40.

// jrdGas is the gas FreeWork consumed on the paid declaration of jrdExcluded at height 20, measured on the tree
// before the rule, with nothing of it written.
const jrdGas = uint64(2345)

// jrdExcluded sets the judge "mF" excluded: declared at `declared`, three missed draws, the cap of the params.
func jrdExcluded(t *testing.T, k keeper.Keeper, ctx context.Context, declared uint64) {
	t.Helper()
	p, err := k.Params.Get(ctx)
	require.NoError(t, err)
	p.JudgeMissedDrawsMax = 3
	require.NoError(t, k.Params.Set(ctx, p))
	require.NoError(t, k.MinerJudge.Set(ctx, "mF"))
	require.NoError(t, k.MinerJudgeDeclaredHeight.Set(ctx, "mF", declared))
	require.NoError(t, k.MinerMissedDraws.Set(ctx, "mF", 3))
}

func jrdDeclare(op string, judge bool) []sdk.Msg {
	return []sdk.Msg{&types.MsgDeclareJudge{Creator: op, MinerId: "mF", Judge: judge}}
}

func jrdArm(t *testing.T, k keeper.Keeper, ctx sdk.Context) {
	t.Helper()
	require.NoError(t, keeper.NewMigrator(k).ArmJudgeRules(ctx.WithBlockHeight(0)))
}

// Armed, the declaration of an excluded judge is free once in an epoch: the free one resets the count and dates
// the declaration in the epoch, so the next exclusion in the same epoch pays and the one of the next epoch is
// free again. CheckTx counts at the next height (free_work.go::quotaHeight), the height the transaction lands at.
// Off, every such declaration pays, as on epoch 16.
func TestJudgeRulesRedeclareAnExcludedJudgeForFreeOncePerEpoch(t *testing.T) {
	for _, armed := range []bool{false, true} {
		t.Run(fmt.Sprintf("armed=%v", armed), func(t *testing.T) {
			f, ctx, op, opBz := freeFixture(t)
			f.emission.epochBlocks = 100
			jrdExcluded(t, f.keeper, ctx, 40)
			if armed {
				jrdArm(t, f.keeper, ctx)
			}
			free := func(c sdk.Context) bool {
				t.Helper()
				ok, err := f.keeper.FreeWork(c, jrdDeclare(op, true), [][]byte{opBz}, true, 500)
				require.NoError(t, err)
				return ok
			}
			require.False(t, free(ctx.WithBlockHeight(99)), "epoch 1, the epoch of the last declaration: it pays")
			require.False(t, free(ctx.WithBlockHeight(100)), "100 closes epoch 1: it pays")
			require.Equal(t, armed, free(ctx.WithBlockHeight(100).WithIsCheckTx(true)), "CheckTx at 100 lands at 101, in epoch 2")
			require.Equal(t, armed, free(ctx.WithBlockHeight(150)), "epoch 2: free under the rules only")
			if !armed {
				return
			}
			_, err := keeper.NewMsgServerImpl(f.keeper).DeclareJudge(ctx.WithBlockHeight(150), jrdDeclare(op, true)[0].(*types.MsgDeclareJudge))
			require.NoError(t, err)
			has, err := f.keeper.MinerMissedDraws.Has(ctx, "mF")
			require.NoError(t, err)
			require.False(t, has, "the free declaration resets the count, as a paid one does")

			require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, "mF", 3))
			require.False(t, free(ctx.WithBlockHeight(160)), "excluded again in epoch 2: the second way back of the epoch pays")
			require.False(t, free(ctx.WithBlockHeight(200)), "200, the last block of epoch 2, still pays")
			require.True(t, free(ctx.WithBlockHeight(200).WithIsCheckTx(true)), "CheckTx at 200 lands at 201, in epoch 3")
			require.True(t, free(ctx.WithBlockHeight(201)), "epoch 3: free again")
		})
	}
}

// jrdWindow sets the judge verdict window of the params and returns them.
func jrdWindow(t *testing.T, f *fixture, ctx sdk.Context, window uint64) types.Params {
	t.Helper()
	p, err := f.keeper.Params.Get(ctx)
	require.NoError(t, err)
	p.JudgeVerdictWindowBlocks = window
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	return p
}

// A judge under the cap whose window lapsed is drawn no more (judge.go::eligibleAsJudgeAt), and on epoch 16 its
// declaration with a count paid: with an empty wallet it stayed out for good. Armed, a judge the draws skip, for
// its count or for its window, declares again for free once per emission epoch; a judge the draws still seat
// pays. Off, every declaration with a count pays. The first cases are the review bench
// TestRevEcoWindowStrandedUnderCap (economics lens), with the expectation of the fix.
func TestJudgeRulesRedeclareAJudgeTheDrawsSkipForFreeOncePerEpoch(t *testing.T) {
	for _, armed := range []bool{false, true} {
		for _, missed := range []uint64{1, 2, 3} {
			t.Run(fmt.Sprintf("armed=%v/missed=%d", armed, missed), func(t *testing.T) {
				f, ctx, op, opBz := freeFixture(t)
				f.emission.epochBlocks = 100
				jrdExcluded(t, f.keeper, ctx, 40)
				require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, "mF", missed))
				p := jrdWindow(t, f, ctx, 50)
				if armed {
					jrdArm(t, f.keeper, ctx)
				}
				for _, h := range []int64{150, 10_000} {
					c := ctx.WithBlockHeight(h)
					require.False(t, f.keeper.EligibleAsJudgeAtForTest(c, "mF", uint64(h), p), "out of its window: never drawn again")
					free, err := f.keeper.FreeWork(c, jrdDeclare(op, true), [][]byte{opBz}, true, 500)
					require.NoError(t, err)
					require.Equal(t, armed, free, "height %d", h)
				}
			})
		}
	}
	setup := func(t *testing.T) (*fixture, sdk.Context, func(int64) (bool, error), string) {
		f, ctx, op, opBz := freeFixture(t)
		f.emission.epochBlocks = 100
		jrdExcluded(t, f.keeper, ctx, 40)
		require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, "mF", 1))
		jrdWindow(t, f, ctx, 50)
		jrdArm(t, f.keeper, ctx)
		return f, ctx, func(h int64) (bool, error) {
			return f.keeper.FreeWork(ctx.WithBlockHeight(h), jrdDeclare(op, true), [][]byte{opBz}, true, 500)
		}, op
	}
	t.Run("once per epoch, and only out of the draws", func(t *testing.T) {
		f, ctx, free, op := setup(t)
		mustFree := func(h int64) bool {
			t.Helper()
			ok, err := free(h)
			require.NoError(t, err)
			return ok
		}
		require.NoError(t, f.keeper.MinerLastVerdictHeight.Set(ctx, "mF", 140))
		require.False(t, mustFree(150), "a verdict 10 blocks ago: the draws seat it, it pays")
		require.True(t, mustFree(191), "the window of its verdict lapsed at 191: free")
		_, err := keeper.NewMsgServerImpl(f.keeper).DeclareJudge(ctx.WithBlockHeight(191), jrdDeclare(op, true)[0].(*types.MsgDeclareJudge))
		require.NoError(t, err)
		require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, "mF", 1))
		require.False(t, mustFree(195), "declared at 191, within its window: it pays")
		jrdWindow(t, f, ctx, 3)
		require.False(t, mustFree(195), "out of the draws again, in the epoch of its last declaration: it pays")
		require.True(t, mustFree(201), "epoch 3: free again")
	})
	t.Run("a count without a pool entry", func(t *testing.T) {
		f, ctx, free, _ := setup(t)
		jrdWindow(t, f, ctx, 1000)
		require.NoError(t, f.keeper.MinerJudge.Remove(ctx, "mF"))
		ok, err := free(150)
		require.NoError(t, err)
		require.True(t, ok, "outside the pool the draws skip it: free")
	})
	t.Run("an unreadable verdict date", func(t *testing.T) {
		f, _, free, _ := setup(t)
		jobsKV(t, f).Set(append(append([]byte{}, types.MinerLastVerdictHeightKey.Bytes()...), "mF"...), []byte{0xff, 0xff, 0xff})
		ok, err := free(150)
		require.Error(t, err, "a store that cannot answer grants nothing and says so")
		require.False(t, ok)
	})
}

// Armed, everything outside the bound pays: a withdrawal, a judge the draws still seat, a declaration with no date, a
// signer that does not operate the miner, an epoch of 0 blocks, a keeper without x/emission. Unreadable emission
// params, marker, declaration date or count grant nothing and say so. Each case is checked against the control, which is
// free.
func TestJudgeRulesRedeclarationPaysOutsideItsBound(t *testing.T) {
	setup := func(t *testing.T) (*fixture, sdk.Context, string, []byte) {
		f, ctx, op, opBz := freeFixture(t)
		f.emission.epochBlocks = 100
		jrdExcluded(t, f.keeper, ctx, 40)
		jrdArm(t, f.keeper, ctx)
		return f, ctx.WithBlockHeight(150), op, opBz
	}
	cases := map[string]struct {
		change func(t *testing.T, f *fixture, ctx sdk.Context)
		judge  bool
		free   bool
	}{
		"control":    {func(*testing.T, *fixture, sdk.Context) {}, true, true},
		"withdrawal": {func(*testing.T, *fixture, sdk.Context) {}, false, false},
		"under the cap, still drawn": {func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, "mF", 2))
		}, true, false},
		"no declaration date": {func(t *testing.T, f *fixture, ctx sdk.Context) {
			require.NoError(t, f.keeper.MinerJudgeDeclaredHeight.Remove(ctx, "mF"))
		}, true, false},
		"an epoch of 0 blocks": {func(_ *testing.T, f *fixture, _ sdk.Context) { f.emission.epochBlocks = 0 }, true, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, ctx, op, opBz := setup(t)
			c.change(t, f, ctx)
			free, err := f.keeper.FreeWork(ctx, jrdDeclare(op, c.judge), [][]byte{opBz}, true, 500)
			require.NoError(t, err)
			require.Equal(t, c.free, free)
		})
	}
	for name, key := range map[string][]byte{
		"an unreadable marker":           append([]byte{}, types.JudgeRulesHeightKey.Bytes()...),
		"an unreadable declaration date": append(append([]byte{}, types.MinerJudgeDeclaredHeightKey.Bytes()...), "mF"...),
		"an unreadable count":            append(append([]byte{}, types.MinerMissedDrawsKey.Bytes()...), "mF"...),
	} {
		t.Run(name, func(t *testing.T) {
			f, ctx, op, opBz := setup(t)
			jobsKV(t, f).Set(key, []byte{0xff, 0xff, 0xff})
			free, err := f.keeper.FreeWork(ctx, jrdDeclare(op, true), [][]byte{opBz}, true, 500)
			require.Error(t, err, "a store that cannot answer grants nothing and says so")
			require.False(t, free)
		})
	}
	t.Run("a signer that does not operate the miner", func(t *testing.T) {
		f, ctx, _, _ := setup(t)
		other := ssAddr20(t, f, "other-op")
		otherBz, err := f.addressCodec.StringToBytes(other)
		require.NoError(t, err)
		free, err := f.keeper.FreeWork(ctx, jrdDeclare(other, true), [][]byte{otherBz}, true, 500)
		require.NoError(t, err)
		require.False(t, free)
	})
	for name, em := range map[string]types.EmissionKeeper{
		"no x/emission":            nil,
		"unreadable emission":      failingEpochEmission{&mockEmissionKeeper{epochBlocks: 100}},
		"readable emission, again": &mockEmissionKeeper{epochBlocks: 100},
	} {
		t.Run(name, func(t *testing.T) {
			k, ctx, op := boundKeeperWith(t, em)
			opBz, err := sdk.AccAddressFromBech32(op)
			require.NoError(t, err)
			p, err := k.Params.Get(ctx)
			require.NoError(t, err)
			p.FreeMsgsPerMinerPerBlock, p.FreeMsgsPerBlock, p.FreeTxMaxGas = 2, 3, 1000
			require.NoError(t, k.Params.Set(ctx, p))
			require.NoError(t, k.Miner.Set(ctx, "mF", types.Miner{MinerId: "mF", Operator: op, Creator: op, Stake: 1000}))
			jrdExcluded(t, k, ctx, 40)
			jrdArm(t, k, ctx)
			free, err := k.FreeWork(ctx, jrdDeclare(op, true), [][]byte{opBz}, true, 500)
			switch name {
			case "unreadable emission":
				require.Error(t, err, "unreadable emission params grant nothing and say so")
				require.False(t, free)
			case "no x/emission":
				require.NoError(t, err)
				require.False(t, free, "without x/emission no epoch bounds the way back: it pays")
			default:
				require.NoError(t, err)
				require.True(t, free, "the same keeper with readable emission params: free")
			}
		})
	}
}

// Off, the paid declaration of an excluded judge costs the gas it cost on epoch 16: FreeWork runs in the ante, and
// the gas of a transaction is hashed into the block results.
func TestJudgeRulesOffLeaveTheGasOfAPaidRedeclarationUnchanged(t *testing.T) {
	f, ctx, op, opBz := freeFixture(t)
	f.emission.epochBlocks = 100
	jrdExcluded(t, f.keeper, ctx, 4)
	c := ctx.WithBlockHeight(20).WithGasMeter(storetypes.NewGasMeter(1_000_000))
	free, err := f.keeper.FreeWork(c, jrdDeclare(op, true), [][]byte{opBz}, true, 500)
	require.NoError(t, err)
	require.False(t, free)
	t.Logf("gas of the paid declaration: %d", c.GasMeter().GasConsumed())
	require.Equal(t, jrdGas, c.GasMeter().GasConsumed())
}

// judgeDrawnAt (judge_rules.go), the checked twin rule 2 asks, answers what the draws ask (judge.go::eligibleAsJudgeAt)
// on every readable state of the four entries: pool entry, count below, at and above the cap or absent, verdict
// and declaration dates absent, old or recent, at heights before, at, inside and past the window of each date.
func TestJudgeRulesDrawnAtAgreesWithTheDraws(t *testing.T) {
	f, ctx, _, _ := freeFixture(t)
	p := jrdWindow(t, f, ctx, 50)
	p.JudgeMissedDrawsMax = 3
	require.NoError(t, f.keeper.Params.Set(ctx, p))
	dates := []int64{-1, 10, 100}
	compared, drawn := 0, 0
	for _, inPool := range []bool{false, true} {
		for _, missed := range []int64{-1, 0, 2, 3, 4} {
			for _, verdict := range dates {
				for _, declared := range dates {
					require.NoError(t, f.keeper.MinerJudge.Remove(ctx, "mF"))
					require.NoError(t, f.keeper.MinerMissedDraws.Remove(ctx, "mF"))
					require.NoError(t, f.keeper.MinerLastVerdictHeight.Remove(ctx, "mF"))
					require.NoError(t, f.keeper.MinerJudgeDeclaredHeight.Remove(ctx, "mF"))
					if inPool {
						require.NoError(t, f.keeper.MinerJudge.Set(ctx, "mF"))
					}
					if missed >= 0 {
						require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, "mF", uint64(missed)))
					}
					if verdict >= 0 {
						require.NoError(t, f.keeper.MinerLastVerdictHeight.Set(ctx, "mF", uint64(verdict)))
					}
					if declared >= 0 {
						require.NoError(t, f.keeper.MinerJudgeDeclaredHeight.Set(ctx, "mF", uint64(declared)))
					}
					for _, h := range []uint64{0, 10, 60, 61, 100, 150, 151, 1000} {
						want := f.keeper.EligibleAsJudgeAtForTest(ctx, "mF", h, p)
						got, err := f.keeper.JudgeDrawnAtForTest(ctx, "mF", h, p)
						require.NoError(t, err)
						require.Equal(t, want, got, "pool=%v missed=%d verdict=%d declared=%d height=%d", inPool, missed, verdict, declared, h)
						compared++
						if got {
							drawn++
						}
					}
				}
			}
		}
	}
	require.Equal(t, 2*5*3*3*8, compared)
	require.Positive(t, drawn, "both answers are reached")
	require.Less(t, drawn, compared, "both answers are reached")
}

// Where eligibleAsJudgeAt takes a read that fails for an answer, its checked twin returns the error and does not
// say the judge is drawn: a count, a verdict date or a declaration date that cannot be decoded. The verdict date
// lies out of the window, so the twin reads all three.
func TestJudgeRulesDrawnAtSaysWhenItCannotRead(t *testing.T) {
	for name, prefix := range map[string][]byte{
		"count":            types.MinerMissedDrawsKey.Bytes(),
		"verdict date":     types.MinerLastVerdictHeightKey.Bytes(),
		"declaration date": types.MinerJudgeDeclaredHeightKey.Bytes(),
	} {
		t.Run(name, func(t *testing.T) {
			f, ctx, _, _ := freeFixture(t)
			p := jrdWindow(t, f, ctx, 50)
			require.NoError(t, f.keeper.MinerJudge.Set(ctx, "mF"))
			require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, "mF", 1))
			require.NoError(t, f.keeper.MinerLastVerdictHeight.Set(ctx, "mF", 10))
			require.NoError(t, f.keeper.MinerJudgeDeclaredHeight.Set(ctx, "mF", 20))
			drawn, err := f.keeper.JudgeDrawnAtForTest(ctx, "mF", 70, p)
			require.NoError(t, err)
			require.True(t, drawn, "control: the verdict is 60 blocks old, the declaration 50: drawn on its declaration")
			jobsKV(t, f).Set(append(append([]byte{}, prefix...), "mF"...), []byte{0xff, 0xff, 0xff})
			drawn, err = f.keeper.JudgeDrawnAtForTest(ctx, "mF", 70, p)
			require.Error(t, err)
			require.False(t, drawn)
		})
	}
}
