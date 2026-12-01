package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The delay bound and the two default delays are durations written in blocks at the target interval of
// x/chaintime: ten years for the bound, seven days for each delay. The bound refuses a delay that would make a
// registration or a retirement unreachable, so a bound five times too wide (a count written at 1 s per block) would
// let such a delay pass Validate with no other test noticing; the counts are pinned at the 5 s target as well.
func TestDelayBoundsKeepTheirDurations(t *testing.T) {
	require.Equal(t, 10*chaintime.Year, chaintime.Seconds(types.MaxDelayBlocks), "the delay bound is ten years")
	require.Equal(t, uint64(63_072_000), types.MaxDelayBlocks, "ten years at the 5 s target interval")
	for name, v := range map[string]uint64{
		"min_announce_blocks":   types.DefaultMinAnnounceBlocks,
		"min_transition_blocks": types.DefaultMinTransitionBlocks,
	} {
		require.Equal(t, 7*chaintime.Day, chaintime.Seconds(v), "the default %s is seven days", name)
		require.Equal(t, uint64(120_960), v, "the default %s is seven days at the 5 s target interval", name)
	}
	p := types.DefaultParams()
	p.MinAnnounceBlocks = types.MaxDelayBlocks + 1
	require.Error(t, p.Validate(), "a delay one block above ten years is refused")
}
