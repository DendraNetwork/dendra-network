package keeper_test

import (
	"testing"

	"cosmossdk.io/collections"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Consensus epoch 16, the sealed juries against the seat weights of the stake wave (stake.go::seatWeight):
// a juror weighs in a tally what it weighed when it was seated, on the key of the committee it sits on.

// Rule: a sealed redo jury is tallied with the weights fixed at its seating, read on the redo committee's
// key. Here four invalid votes of 1000 each face one valid vote whose miner raised its stake to 10 000
// after the draw: weighed as seated, the four outweigh it and the primary is slashed; weighed on the live
// stake (the audit key, where the redo seats have no fixed weight), the raised vote would win.
func TestS5_TheSealedRedoTallyWeighsTheSeatsAsSeated(t *testing.T) {
	f, srv, ids, ops, disp := s5RedoCase(t, "open+paid+optimistic+disputed")
	redo := keeper.RedoAnchorKeyForTest("jR5")
	for _, id := range ids {
		require.NoError(t, f.keeper.SeatWeight.Set(f.ctx, collections.Join(redo, id), 1000)) // what the anchoring fixes
	}
	vote := func(i int) types.VerdictVote {
		if i == 4 {
			return vVal
		}
		return vInv
	}
	for i, id := range ids {
		require.NoError(t, s5SealJ(f, srv, 3, "jR5", id, ops[i], s5Redo, vote(i), s5Salt(i)))
	}
	m, err := f.keeper.Miner.Get(f.ctx, ids[4])
	require.NoError(t, err)
	m.Stake = 10_000
	require.NoError(t, gvSetMiner(f, f.ctx, ids[4], m))
	for i, id := range ids {
		require.NoError(t, s5RevealJ(f, srv, 12, "jR5", id, ops[i], s5Redo, vote(i), s5Salt(i)))
	}
	_, err = srv.AdjudicateDispute(s5At(f, 14), &types.MsgAdjudicateDispute{Creator: disp, JobId: "jR5"})
	require.NoError(t, err)
	require.Contains(t, s5State(t, f, "jR5"), "+resolved+adjudicated")
	p, err := f.keeper.Miner.Get(f.ctx, "pR")
	require.NoError(t, err)
	require.Less(t, p.Stake, uint64(1_000_000), "four invalid weighed as seated outweigh the raised valid vote")
}

// Rule: a replacement seat has its weight fixed when it is seated, like a seat of the draw, and a seat
// kept through the round keeps the weight of its own seating: a stake raised between the draw and the
// replacement buys no weight.
func TestS5_AReplacementWeighsAsSeatedAndAKeptSeatAsDrawn(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	ids, ops, _ := s5Rounds(t, f, "jRw", 5, 4, 2)
	m0, err := f.keeper.Miner.Get(f.ctx, ids[0])
	require.NoError(t, err)
	drawn := m0.Stake
	require.NoError(t, f.keeper.SeatWeight.Set(f.ctx, collections.Join("jRw", ids[0]), drawn)) // what the anchoring fixes
	// Two seals of five: below the bar of 4.
	for i := 0; i < 2; i++ {
		require.NoError(t, s5SealR(f, srv, 3, "jRw", ids[i], ops[i], 1, vInv, s5Salt(i)))
	}
	m0.Stake = drawn * 10
	require.NoError(t, gvSetMiner(f, f.ctx, ids[0], m0))
	require.NoError(t, f.keeper.EndBlock(s5At(f, 11)))

	seats := s5Seats(t, f, "jRw")
	require.Len(t, seats, 5)
	for _, id := range seats[2:] {
		m, err := f.keeper.Miner.Get(f.ctx, id)
		require.NoError(t, err)
		w, err := f.keeper.SeatWeight.Get(f.ctx, collections.Join("jRw", id))
		require.NoError(t, err, "a replacement's weight is fixed at its seating: %s", id)
		require.Equal(t, f.keeper.SeatWeightForTest(f.ctx, "no-such-committee", id, m.Stake), w,
			"fixed at the jury weight of its stake when seated: %s", id)
	}
	kept, err := f.keeper.SeatWeight.Get(f.ctx, collections.Join("jRw", ids[0]))
	require.NoError(t, err)
	require.Equal(t, drawn, kept, "a kept seat keeps the weight of its draw")
}
