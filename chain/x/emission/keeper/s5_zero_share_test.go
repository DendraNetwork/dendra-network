package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// Invariant behind the zero-share filter of judge_pay.go::judgesOwed: a seat with no share changes
// nothing in an epoch. Its share adds nothing to the total, the merge sorts the seats by address so it
// moves no other seat, and its payout, the budget times zero, is never positive and so never paid. The
// filter is therefore equivalent to its absence; this test holds either way and shows why.
func TestS5_AZeroShareSeatChangesNothing(t *testing.T) {
	type out struct {
		ev   map[string]string
		a, z uint64
	}
	run := func(seats []types.JudgeSeat) out {
		f, src := s5Judges(t, 18_000_000, 100_000, 2000, 1_000_000)
		src.seats = seats
		ev := f.epoch(t)
		return out{ev, f.bank.bal(f.ctx, acct("judge-a")), f.bank.bal(f.ctx, acct("judge-z"))}
	}
	a, z := acct("judge-a"), acct("judge-z")
	ref := run([]types.JudgeSeat{{Payee: a, Shares: 3}})
	with := run([]types.JudgeSeat{{Payee: z, Shares: 0}, {Payee: a, Shares: 3}, {Payee: a, Shares: 0}})
	require.Equal(t, ref, with, "a zero share beside a paid seat changes no event and no balance")
	require.Zero(t, with.z)
	require.Positive(t, with.a, "premise: the paid seat is paid")

	none := run(nil)
	zeroOnly := run([]types.JudgeSeat{{Payee: z, Shares: 0}})
	require.Equal(t, none, zeroOnly, "zero shares only is an epoch with no seat")
	require.Equal(t, "no_seats", zeroOnly.ev["judge"])
}
