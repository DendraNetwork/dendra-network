package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// decidedBlockSeconds is `block_interval.seconds` of the mainnet genesis table, which
// app/block_interval_table_test.go::TestTargetBlockSecondsIsTheTables holds equal to chaintime.TargetBlockSeconds.
// It is written here as the decided figure, so that this test turns red if the rule stops converting at it.
const decidedBlockSeconds = 5

// disputeWindowParams is a parameter set that validates except, possibly, for the rule that keeps the unbonding
// queue longer than the dispute window: a dispute window of `window` blocks, a resolve timeout after it, and an
// unbonding delay of `unbonding` seconds.
func disputeWindowParams(window, unbonding uint64) types.Params {
	p := types.DefaultParams()
	p.DisputeWindow = window
	p.AuditResolveTimeout = window + 10
	if p.EffectiveMinerPruneBlocks() < window {
		p.MinerPruneBlocks = window
	}
	s := *p.Stake
	s.UnbondingSeconds = unbonding
	p.Stake = &s
	return p
}

// A dispute window counts blocks and the unbonding delay counts seconds; the rule compares them at the target
// interval. At five seconds per block, a window of D blocks lasts 5D seconds, so an unbonding delay from D up to
// 5D - 1 seconds would pay a withdrawal before a dispute opened at the end of the window could reach it. Those
// delays were accepted while the rule converted at one second per block.
func TestDisputeWindowIsCountedAtTheTargetInterval(t *testing.T) {
	const window = uint64(1_000)
	for _, unbonding := range []uint64{window, 2 * window, decidedBlockSeconds*window - 1} {
		require.ErrorContains(t, disputeWindowParams(window, unbonding).Validate(), "outlasts stake.unbonding_seconds",
			"a dispute window of %d blocks lasts %d s at %d s per block, longer than an unbonding delay of %d s",
			window, decidedBlockSeconds*window, decidedBlockSeconds, unbonding)
	}
	require.NoError(t, disputeWindowParams(window, decidedBlockSeconds*window).Validate(),
		"an unbonding delay of exactly the window's duration is the boundary, and it is allowed")
	require.NoError(t, disputeWindowParams(window, decidedBlockSeconds*window+1).Validate())
	// The dispute window is no longer dormant anywhere: the optimistic mode, the only one accepted (G160), requires
	// one. The shortest, a single block, is compared like the others.
	require.ErrorContains(t, disputeWindowParams(0, 1).Validate(), "requires dispute_window > 0")
	require.NoError(t, disputeWindowParams(1, decidedBlockSeconds).Validate())
	require.ErrorContains(t, disputeWindowParams(1, decidedBlockSeconds-1).Validate(), "outlasts stake.unbonding_seconds")
}
