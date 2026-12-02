package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The two compiled vitality windows are durations, written in days at the target interval: three days to stay
// summonable as a juror, seven to stay registered. When the target interval was aligned from 1 s to 5 s at the
// mainnet genesis reset (G7), their block counts went from 259 200 and 604 800 to 51 840 and 120 960, so that the
// durations stayed what the windows were written for. The counts are pinned here as well, since the kit copies
// them (dendra/onchain-staging/dendra_judge_defaults_test.py holds those copies to this tree), and the order
// between the two windows is the one hasOpenObligation was designed under.
func TestVitalityWindowsKeepTheirDurations(t *testing.T) {
	require.Equal(t, chaintime.Blocks(3*chaintime.Day), keeper.JurorFreshnessBlocksForTest, "the juror window is three days")
	require.Equal(t, chaintime.Blocks(7*chaintime.Day), keeper.MinerPruneBlocksForTest, "the eviction window is seven days")
	require.Equal(t, uint64(51_840), keeper.JurorFreshnessBlocksForTest, "three days at the 5 s target interval")
	require.Equal(t, uint64(120_960), keeper.MinerPruneBlocksForTest, "seven days at the 5 s target interval")
	require.Less(t, keeper.JurorFreshnessBlocksForTest, keeper.MinerPruneBlocksForTest,
		"a miner stops being summoned before it is evicted")
	// Params.Validate compares the windows in force, and at 0 it reads the compiled windows from x/jobs/types
	// (vitality_defaults.go): they must be the ones the keeper applies, or Validate checks an order nobody runs.
	require.Equal(t, keeper.JurorFreshnessBlocksForTest, types.CompiledJurorFreshnessBlocks, "Validate sees the keeper's freshness")
	require.Equal(t, keeper.MinerPruneBlocksForTest, types.CompiledMinerPruneBlocks, "Validate sees the keeper's prune window")
	p := keeper.RedundantTestParams()
	require.Equal(t, keeper.JurorFreshnessBlocksForTest, p.EffectiveJurorFreshnessBlocks(), "at 0, the freshness in force is the compiled one")
	require.Equal(t, keeper.MinerPruneBlocksForTest, p.EffectiveMinerPruneBlocks(), "at 0, the prune window in force is the compiled one")
}
