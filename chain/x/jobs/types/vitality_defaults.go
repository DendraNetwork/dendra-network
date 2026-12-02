package types

import "github.com/DendraNetwork/dendra-network/chain/x/chaintime"

// The two vitality windows a parameter at 0 selects, as Params.Validate must see them. The keeper applies them
// (keeper/miner_vitality.go::jurorFreshnessBlocks and ::minerPruneBlocks, held equal to these by
// keeper/vitality_durations_test.go::TestVitalityWindowsKeepTheirDurations). Validate compares the windows in
// force, not only the posted ones: a posted freshness above the compiled prune window, with the prune left at 0,
// would evict from the registry a miner the chain still summons as a juror.
const (
	// CompiledJurorFreshnessBlocks is the juror freshness window when juror_freshness_blocks is 0: 3 days at the
	// target interval of x/chaintime.
	CompiledJurorFreshnessBlocks = uint64(3 * chaintime.Day / chaintime.TargetBlockSeconds)
	// CompiledMinerPruneBlocks is the eviction window when miner_prune_blocks is 0: 7 days at the target
	// interval of x/chaintime.
	CompiledMinerPruneBlocks = uint64(7 * chaintime.Day / chaintime.TargetBlockSeconds)
)

// EffectiveJurorFreshnessBlocks is the juror freshness window in force: the posted value, or the compiled one at 0.
func (p Params) EffectiveJurorFreshnessBlocks() uint64 {
	if p.JurorFreshnessBlocks > 0 {
		return p.JurorFreshnessBlocks
	}
	return CompiledJurorFreshnessBlocks
}

// EffectiveMinerPruneBlocks is the eviction window in force: the posted value, or the compiled one at 0.
func (p Params) EffectiveMinerPruneBlocks() uint64 {
	if p.MinerPruneBlocks > 0 {
		return p.MinerPruneBlocks
	}
	return CompiledMinerPruneBlocks
}
