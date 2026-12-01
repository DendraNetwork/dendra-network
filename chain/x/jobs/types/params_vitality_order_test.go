package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The vitality order is checked on the windows in force. A parameter at 0 selects a compiled window
// (types.CompiledJurorFreshnessBlocks, types.CompiledMinerPruneBlocks), and the compiled windows are durations at
// the target interval: 3 and 7 days at 5 s. A vote that leaves miner_prune_blocks at 0 under the mainnet's posted
// freshness of 500000 blocks (about 29 days) would evict after 7 days a miner the chain still summons as a juror for
// 29; comparing only posted values let that pass.
func TestVitalityOrderComparesTheWindowsInForce(t *testing.T) {
	require.Equal(t, 3*chaintime.Day, chaintime.Seconds(types.CompiledJurorFreshnessBlocks), "the compiled freshness is three days")
	require.Equal(t, 7*chaintime.Day, chaintime.Seconds(types.CompiledMinerPruneBlocks), "the compiled prune window is seven days")
	require.GreaterOrEqual(t, types.CompiledMinerPruneBlocks, types.CompiledJurorFreshnessBlocks, "the compiled windows are in order")

	p := types.DefaultParams()
	require.Zero(t, p.JurorFreshnessBlocks, "premise: the default selects the compiled freshness")
	require.Zero(t, p.MinerPruneBlocks, "premise: the default selects the compiled prune window")
	require.NoError(t, p.Validate(), "both compiled windows, in order")

	// Freshness posted, prune at 0: the compiled prune window is what is compared.
	p.JurorFreshnessBlocks = 500_000
	require.ErrorContains(t, p.Validate(), "miner_prune_blocks", "a posted freshness above the compiled prune window is refused")
	p.JurorFreshnessBlocks = types.CompiledMinerPruneBlocks + 1
	require.Error(t, p.Validate(), "one block above the compiled prune window is refused")
	p.JurorFreshnessBlocks = types.CompiledMinerPruneBlocks
	require.NoError(t, p.Validate(), "equal to the compiled prune window is the boundary")
	p.JurorFreshnessBlocks = 500_000
	p.MinerPruneBlocks = 604_800
	require.NoError(t, p.Validate(), "the mainnet table's pair: both posted, in order")

	// Prune posted, freshness at 0: the compiled freshness is what is compared.
	p = types.DefaultParams()
	p.MinerPruneBlocks = types.CompiledJurorFreshnessBlocks - 1
	require.ErrorContains(t, p.Validate(), "juror_freshness_blocks", "a posted prune window below the compiled freshness is refused")
	p.MinerPruneBlocks = types.CompiledJurorFreshnessBlocks
	require.NoError(t, p.Validate(), "equal to the compiled freshness is the boundary")

	// Judge verdict window posted, freshness at 0: it is compared to the compiled freshness.
	p = types.DefaultParams()
	p.JudgeVerdictWindowBlocks = types.CompiledJurorFreshnessBlocks - 1
	require.ErrorContains(t, p.Validate(), "judge_verdict_window_blocks", "a judge window below the compiled freshness is refused")
	p.JudgeVerdictWindowBlocks = types.CompiledJurorFreshnessBlocks
	require.NoError(t, p.Validate(), "equal to the compiled freshness is the boundary")
}

// The prune window must outlast the dispute window, and at 0 the prune window in force is the compiled one.
func TestPruneInForceOutlastsTheDisputeWindow(t *testing.T) {
	w := types.CompiledMinerPruneBlocks + 1
	p := disputeWindowParams(w, w*decidedBlockSeconds)
	p.MinerPruneBlocks = 0
	require.ErrorContains(t, p.Validate(), "dispute_window", "a dispute window above the compiled prune window is refused")
	p.MinerPruneBlocks = w
	require.NoError(t, p.Validate(), "a posted prune window equal to the dispute window is the boundary")
	p = disputeWindowParams(types.CompiledMinerPruneBlocks, types.CompiledMinerPruneBlocks*decidedBlockSeconds)
	p.MinerPruneBlocks = 0
	require.NoError(t, p.Validate(), "a dispute window equal to the compiled prune window is the boundary")
}
