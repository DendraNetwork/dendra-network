package keeper_test

import (
	"context"
	"fmt"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// Consensus epoch 16, wave 3: the judges' pay, emission side (keeper/judge_pay.go). The x/jobs side
// is x/jobs/keeper/s5_judge_pay_test.go. The fixture is the presence fixture of presence_test.go.

type fakeJudges struct {
	seats []types.JudgeSeat
	dues  []types.UnwoundDue
	err   error
	calls int

	payErr error
	held   []heldSeatPay
	move   func(ctx context.Context, from string, payee sdk.AccAddress, amt uint64) error
}

func (s *fakeJudges) TakeUnwoundDues(context.Context) ([]types.UnwoundDue, error) {
	out := s.dues
	s.dues = nil
	return out, nil
}

// heldSeatPay is one call of PayJudgeSeat.
type heldSeatPay struct {
	from, miner string
	payee       sdk.AccAddress
	amt         uint64
}

// PayJudgeSeat records the held seat pay and moves it with move when set; payErr refuses it.
func (s *fakeJudges) PayJudgeSeat(ctx context.Context, from, miner string, payee sdk.AccAddress, amt uint64) error {
	if s.payErr != nil {
		return s.payErr
	}
	if s.move != nil {
		if err := s.move(ctx, from, payee, amt); err != nil {
			return err
		}
	}
	s.held = append(s.held, heldSeatPay{from, miner, payee, amt})
	return nil
}

func (s *fakeJudges) TakeJudgeSeats(context.Context) ([]types.JudgeSeat, error) {
	s.calls++
	out := s.seats
	s.seats = nil // read once, then forgotten, as x/jobs does
	return out, s.err
}

// s5Judges builds a presence epoch with judges' fees F already received, a complement of
// `complementBps` and a judges' cap, the Reserve `reserve`, and a wired source.
func s5Judges(t *testing.T, reserve, fees, complementBps, capPerEpoch uint64) (*presenceFixture, *fakeJudges) {
	t.Helper()
	p := launchPresence()
	p.Presence.JudgeComplementBps = complementBps
	p.Presence.JudgePayCapPerEpoch = capPerEpoch
	f := newPresenceFixture(t, p, reserve)
	src := &fakeJudges{}
	f.k.SetJudgePaySource(src)
	f.bank.setBal(f.ctx, f.mod, reserve+fees)
	require.NoError(t, f.k.AddJudgeFees(f.ctx, fees))
	return f, src
}

func s5JudgeFees(t *testing.T, f *presenceFixture) uint64 {
	t.Helper()
	v, err := f.k.JudgeFees.Get(f.ctx)
	if err != nil {
		return 0
	}
	return v
}

// The identity with the judges' fees: balance == Reserve + WorkPool + AvailPool + JudgeFees.
func s5RequireBacked(t *testing.T, f *presenceFixture) {
	t.Helper()
	w, _ := f.k.WorkPool.Get(f.ctx)
	a, _ := f.k.AvailPool.Get(f.ctx)
	require.Equal(t, f.bank.bal(f.ctx, f.mod), f.reserve(t)+w+a+s5JudgeFees(t, f), "balance(emission) == Reserve + WorkPool + AvailPool + JudgeFees")
}

const s5R = 3_600_000 * dndr // an epoch cap of 1000 DNDR: never binding below

// Rule: the judges' fees are counted in the identity, so the sweep leaves them alone, and with no seat
// they wait for the next epoch.
func TestS5_TheSweepNeverTakesTheJudgesFees(t *testing.T) {
	f, src := s5Judges(t, s5R, 4000, 20000, 1_000_000_000)
	ev := f.epoch(t)
	require.Equal(t, "emission_presence_epoch", ev["type"])
	require.Equal(t, "no_seats", ev["judge"])
	require.Equal(t, "0", ev["swept"], "4000 udndr of judges' fees are not a surplus")
	require.Equal(t, s5R, f.reserve(t))
	require.Equal(t, uint64(4000), s5JudgeFees(t, f), "they wait for a seat")
	require.Equal(t, 1, src.calls)
	s5RequireBacked(t, f)
}

// Rule: the judges are paid per share from their fees plus the complement (fees x bps x factor),
// from the fees first and the Reserve for the rest.
func TestS5_JudgesArePaidPerShareFromTheirFeesAndTheComplement(t *testing.T) {
	f, src := s5Judges(t, s5R, 4000, 20000, 1_000_000_000)
	a, b := acct("judge-a"), acct("judge-b")
	src.seats = []types.JudgeSeat{{Payee: b, Shares: 2}, {Payee: a, Shares: 1}, {Payee: b, Shares: 1}}
	ev := f.epoch(t)
	require.Equal(t, "paid", ev["judge"])
	require.Equal(t, "12000", ev["judge_paid"], "4000 of fees and a complement of twice them")
	require.Equal(t, "8000", ev["judge_from_reserve"])
	require.Equal(t, uint64(3000), f.bank.bal(f.ctx, a))
	require.Equal(t, uint64(9000), f.bank.bal(f.ctx, b), "one payee, its shares merged")
	require.Equal(t, s5R-8000, f.reserve(t))
	require.Zero(t, s5JudgeFees(t, f))
	total, err := f.k.JudgePaidTotal.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(12000), total)
	require.Equal(t, uint64(8000), f.state(t).PeriodOutflow, "only what left the Reserve counts towards the brake")
	s5RequireBacked(t, f)
}

// Rule: the judges' own cap bounds fees and complement together; the fees are spent first.
func TestS5_TheJudgesCapBoundsFeesAndComplementTogether(t *testing.T) {
	f, src := s5Judges(t, s5R, 4000, 20000, 6000)
	a, b := acct("judge-a"), acct("judge-b")
	src.seats = []types.JudgeSeat{{Payee: a, Shares: 1}, {Payee: b, Shares: 3}}
	ev := f.epoch(t)
	require.Equal(t, "6000", ev["judge_paid"])
	require.Equal(t, uint64(1500), f.bank.bal(f.ctx, a))
	require.Equal(t, uint64(4500), f.bank.bal(f.ctx, b))
	require.Equal(t, s5R-2000, f.reserve(t), "4000 from the fees, 2000 from the Reserve")
	require.Zero(t, s5JudgeFees(t, f))
	s5RequireBacked(t, f)

	g, gsrc := s5Judges(t, s5R, 4000, 20000, 0)
	gsrc.seats = []types.JudgeSeat{{Payee: a, Shares: 1}}
	ev = g.epoch(t)
	require.Equal(t, "0", ev["judge_paid"], "a cap of 0 pays nothing")
	require.Equal(t, uint64(4000), s5JudgeFees(t, g))
}

// Rule: the complement shares the single outflow cap pro rata with the other presence.
func TestS5_TheComplementSharesTheSingleOutflowCap(t *testing.T) {
	reserve := uint64(18_000_000) // epoch cap = reserve x 10 % / 360 = 5000
	f, src := s5Judges(t, reserve, 4000, 20000, 1_000_000_000)
	a, b := acct("judge-a"), acct("judge-b")
	src.seats = []types.JudgeSeat{{Payee: a, Shares: 1}, {Payee: b, Shares: 3}}
	ev := f.epoch(t)
	require.Equal(t, "5000", ev["cap"])
	require.Equal(t, "true", ev["prorata"])
	require.Equal(t, "9000", ev["judge_paid"], "the fees and the complement cut to the cap")
	require.Equal(t, uint64(2250), f.bank.bal(f.ctx, a))
	require.Equal(t, uint64(6750), f.bank.bal(f.ctx, b))
	require.Equal(t, reserve-5000, f.reserve(t))
	s5RequireBacked(t, f)
}

// Rule: what the rounding leaves stays in JudgeFees.
func TestS5_TheRoundingStaysInTheJudgesFees(t *testing.T) {
	f, src := s5Judges(t, s5R, 10, 0, 1_000_000_000)
	src.seats = []types.JudgeSeat{{Payee: acct("x"), Shares: 1}, {Payee: acct("y"), Shares: 1}, {Payee: acct("z"), Shares: 1}}
	ev := f.epoch(t)
	require.Equal(t, "9", ev["judge_paid"])
	require.Equal(t, uint64(1), s5JudgeFees(t, f))
	require.Equal(t, s5R, f.reserve(t), "no complement: the Reserve does not move")
	s5RequireBacked(t, f)
}

// Rule: without a wired source, or with a failing one, nobody is paid and the fees wait.
func TestS5_NoSourceNoPayAndTheFeesWait(t *testing.T) {
	p := launchPresence()
	p.Presence.JudgeComplementBps = 20000
	p.Presence.JudgePayCapPerEpoch = 1_000_000_000
	f := newPresenceFixture(t, p, s5R)
	f.bank.setBal(f.ctx, f.mod, s5R+4000)
	require.NoError(t, f.k.AddJudgeFees(f.ctx, 4000))
	ev := f.epoch(t)
	require.Equal(t, "no_source", ev["judge"])
	require.Equal(t, uint64(4000), s5JudgeFees(t, f))

	g, src := s5Judges(t, s5R, 4000, 20000, 1_000_000_000)
	src.err = fmt.Errorf("source down")
	ev = g.epoch(t)
	require.Equal(t, "source_failed", ev["judge"])
	require.Equal(t, uint64(4000), s5JudgeFees(t, g))
	require.Equal(t, s5R, g.reserve(t))
}

// Rule (G90): the dues of honest unwound primaries are paid from the Reserve, at their payee, under
// the single outflow cap, and counted in the brake's outflow.
func TestS5_G90DuesArePaidFromTheReserveUnderTheCap(t *testing.T) {
	f, src := s5Judges(t, s5R, 0, 0, 0)
	m := acct("miner-h")
	src.dues = []types.UnwoundDue{{Payee: m, Amount: 35000}, {Payee: m, Amount: 1000}}
	ev := f.epoch(t)
	require.Equal(t, "paid", ev["unwound"])
	require.Equal(t, "36000", ev["unwound_paid"], "two dues of one payee, one transfer")
	require.Equal(t, uint64(36000), f.bank.bal(f.ctx, m))
	require.Equal(t, s5R-36000, f.reserve(t))
	require.Equal(t, uint64(36000), f.state(t).PeriodOutflow)
	total, err := f.k.UnwoundPaidTotal.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(36000), total)
	s5RequireBacked(t, f)

	small := uint64(18_000_000) // epoch cap 5000
	g, gsrc := s5Judges(t, small, 0, 0, 0)
	gsrc.dues = []types.UnwoundDue{{Payee: m, Amount: 10000}}
	ev = g.epoch(t)
	require.Equal(t, "true", ev["prorata"])
	require.Equal(t, "5000", ev["unwound_paid"], "cut to the single outflow cap")
	require.Equal(t, small-5000, g.reserve(t))
}

// Rule: the judges' fees travel through genesis and must be backed, in both models.
func TestS5_TheJudgesFeesTravelAndMustBeBacked(t *testing.T) {
	f, _ := s5Judges(t, s5R, 4000, 20000, 1_000_000_000)
	gs, err := f.k.ExportGenesis(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(4000), gs.State.JudgeFees)

	unbacked := newPresenceFixture(t, launchPresence(), s5R)
	gs.State.Reserve = s5R
	err = unbacked.k.InitGenesis(unbacked.ctx, *gs)
	require.Error(t, err, "the module holds the Reserve only: the judges' fees are not backed")

	// The reserve split model defers too when the judges' fees are not backed.
	p := types.DefaultParams()
	p.EpochBlocks = 10
	r := newPresenceFixture(t, p, s5R)
	require.NoError(t, r.k.AddJudgeFees(r.ctx, 4000))
	ev := r.epoch(t)
	require.Equal(t, "emission_epoch_deferred", ev["type"], "4000 udndr counted and not held")
}
