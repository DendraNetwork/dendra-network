package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A pay that joins the held entry of its slice never completes before its own hold: the joined entry completes
// at the later of the two times (held_pay.go::queueHeldPay). The first pay comes due at the start of a slice, the
// second an hour later in the same slice: at the first one's time nothing matures, at the second's both do.
func TestHeldPayJoinedPayWaitsItsOwnHold(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	o := p.OpenPhaseOrZero()
	payee := hpMiner(t, f, "jn", 0)
	slice := hpHold / 48 // held_pay.go::heldPaySlice for the hold of R189: 25 200 s
	base := hpGenesis + hpDay
	t0 := base + slice - (base+hpHold)%slice // the first pay comes due at the start of a slice
	at(f, hpHeight+1, t0)
	require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "jn", payee, 3, o, "jA"))
	hpFund(f, 3)
	at(f, hpHeight+2, t0+3600)
	require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "jn", payee, 5, o, "jB"))
	hpFund(f, 5)
	q, es := hpQueue(t, f, "jn")
	require.Len(t, es, 1, "the second pay joins the entry of its slice")
	require.Equal(t, uint64(8), q)
	require.Equal(t, t0+3600+hpHold, es[0].CompletionTime, "the joined entry completes at the later pay's own time")
	// At the first pay's time, and a second before the second's, nothing matures.
	for i, now := range []int64{t0 + hpHold, t0 + 3600 + hpHold - 1} {
		at(f, hpHeight+3+int64(i), now)
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
		require.Equal(t, uint64(0), hpStake(t, f, "jn"), "matured at %d, before the joined pay's hold", now)
	}
	at(f, hpHeight+5, t0+3600+hpHold)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, uint64(8), hpStake(t, f, "jn"), "both pays matured into the stake at the joined pay's time")
	q, _ = hpQueue(t, f, "jn")
	require.Zero(t, q)
}
