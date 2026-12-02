package keeper_test

import (
	"context"
	"errors"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// R272 and R273, the emission side (R272 (3), R273 a): the seat pay of a judge the welcome covers is
// held in part by x/jobs. Such a seat comes marked Held from the source, is paid apart through
// JudgePaySource.PayJudgeSeat, never merged with an unheld seat of the same payee, and a refusal moves nothing.
// The x/jobs side is x/jobs/keeper/judges_without_stake_test.go.

func jcHeldJudges(t *testing.T) (*presenceFixture, *fakeJudges) {
	t.Helper()
	f, src := s5Judges(t, s5R, 4000, 20000, 1_000_000_000)
	src.move = func(ctx context.Context, from string, payee sdk.AccAddress, amt uint64) error {
		return f.bank.SendCoinsFromModuleToAccount(ctx, from, payee, sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(amt))))
	}
	return f, src
}

func TestJudgesWithoutStakeHeldSeatIsPaidThroughTheSource(t *testing.T) {
	f, src := jcHeldJudges(t)
	a, b := acct("judge-a"), acct("judge-b")
	src.seats = []types.JudgeSeat{
		{Payee: a, Shares: 1, MinerId: "ma", Held: true},
		{Payee: a, Shares: 1, MinerId: "ma2"},
		{Payee: b, Shares: 2, MinerId: "mb"},
	}
	ev := f.epoch(t)
	require.Equal(t, "paid", ev["judge"])
	require.Equal(t, "12000", ev["judge_paid"])
	require.Equal(t, []heldSeatPay{{types.ModuleName, "ma", a, 3000}}, src.held, "the held seat, alone, through the source")
	require.Equal(t, uint64(6000), f.bank.bal(f.ctx, a), "3000 held seat + 3000 unheld seat")
	require.Equal(t, uint64(6000), f.bank.bal(f.ctx, b))
	require.Equal(t, s5R-8000, f.reserve(t))
	s5RequireBacked(t, f)
}

// Two held seats of one judge merge into one call; two judges at one payee stay apart.
func TestJudgesWithoutStakeHeldSeatsMergePerJudge(t *testing.T) {
	f, src := jcHeldJudges(t)
	a := acct("judge-a")
	src.seats = []types.JudgeSeat{
		{Payee: a, Shares: 1, MinerId: "m1", Held: true},
		{Payee: a, Shares: 1, MinerId: "m2", Held: true},
		{Payee: a, Shares: 2, MinerId: "m1", Held: true},
	}
	f.epoch(t)
	require.ElementsMatch(t, []heldSeatPay{{types.ModuleName, "m1", a, 9000}, {types.ModuleName, "m2", a, 3000}}, src.held)
	require.Equal(t, uint64(12000), f.bank.bal(f.ctx, a))
	s5RequireBacked(t, f)
}

// A refused held seat pay moves nothing; its amount stays, as for a refused transfer.
func TestJudgesWithoutStakeRefusedHeldSeatKeepsTheAmount(t *testing.T) {
	f, src := jcHeldJudges(t)
	src.payErr = errors.New("refused")
	a, b := acct("judge-a"), acct("judge-b")
	src.seats = []types.JudgeSeat{{Payee: a, Shares: 1, MinerId: "ma", Held: true}, {Payee: b, Shares: 3, MinerId: "mb"}}
	ev := f.epoch(t)
	require.Equal(t, "transfer_failed", ev["judge"])
	require.Equal(t, "9000", ev["judge_paid"])
	require.Zero(t, f.bank.bal(f.ctx, a))
	require.Equal(t, uint64(9000), f.bank.bal(f.ctx, b))
	s5RequireBacked(t, f)
}

// A seat marked held without a judge cannot be held: it is paid straight, merged with its payee.
func TestJudgesWithoutStakeHeldSeatWithoutAJudgeIsPaidStraight(t *testing.T) {
	f, src := jcHeldJudges(t)
	a := acct("judge-a")
	src.seats = []types.JudgeSeat{{Payee: a, Shares: 1, Held: true}, {Payee: a, Shares: 1}}
	f.epoch(t)
	require.Empty(t, src.held)
	require.Equal(t, uint64(12000), f.bank.bal(f.ctx, a))
	s5RequireBacked(t, f)
}
