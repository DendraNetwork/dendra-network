package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Optimistic mode requires the full hold (R114).
//
// Under a partial hold the settlement pays `minerNet - held` to the primary before its audit is even
// drawn, and a caught cheater keeps that part: the clawback refunds only what the module still holds,
// and the client is paid the rest out of the slash. Every hold below 10000 is refused in mode 1; mode 0 is
// refused whatever its hold (G160), and the upper bound still holds.
func TestMode1RequiresTheFullHold(t *testing.T) {
	for _, hold := range []uint64{0, 1, 5000, 9999} {
		p := mode1Coherent()
		p.HoldBps = hold
		err := p.Validate()
		require.Error(t, err, "mode 1 with hold_bps=%d: the part paid at settlement escapes the clawback", hold)
		require.Contains(t, err.Error(), "hold_bps", "refused by the hold rule, not by another bound")
	}
	full := mode1Coherent()
	full.HoldBps = 10000
	require.NoError(t, full.Validate(), "the full hold is the one value mode 1 accepts")

	for _, hold := range []uint64{0, 5000, 10000} {
		p := mode1Coherent()
		p.HoldBps = hold
		requireRedundantRefused(t, p)
	}
	over := mode1Coherent()
	over.HoldBps = 10001
	require.ErrorContains(t, over.Validate(), "hold_bps", "the upper bound still holds")
}
