package types_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestParamsKeeperConversionBounds(t *testing.T) {
	// Epoch 16 counts the dispute window at the target interval against the unbonding delay
	// (params_stake.go::validateEpoch16). With the delay at its ceiling of 2^32 s, as the dispute case sets it,
	// the longest window the queue outlasts is 2^32 / TargetBlockSeconds blocks: the conversion bound itself
	// at 1 s a block, below it at 5 s.
	const longestDispute = uint64(1<<32) / chaintime.TargetBlockSeconds
	// zero, when set, is the refusal the optimistic mode gives the value 0 of the field (G160: the default is
	// that mode, and these four fields are the deferred reveal and the dispute deadlines it requires).
	for _, tc := range []struct {
		name, field, zero string
		cap               uint64
		set               func(*types.Params, uint64)
	}{
		{"work_gate", "work_gate_bps", "", 100000, func(p *types.Params, v uint64) { p.WorkGateBps = v }},
		{"reveal", "committee_reveal_delay", "requires committee_reveal_delay>0", 1 << 32, func(p *types.Params, v uint64) { p.CommitteeRevealDelay = v }},
		{"resolve", "audit_resolve_timeout", "requires audit_resolve_timeout > dispute_window", 1 << 32, func(p *types.Params, v uint64) { p.AuditResolveTimeout = v }},
		{"appeal", "appeal_window", "", 1 << 32, func(p *types.Params, v uint64) { p.AppealWindow = v; p.AuditResolveTimeout = p.DisputeWindow + 1 }},
		// Epoch 16: the unbonding queue must outlast the dispute window, so it is set to its ceiling here. The prune
		// window in force must outlast it too (the compiled one is 7 days), so it is posted at the window.
		{"dispute", "dispute_window", "requires dispute_window > 0", 1 << 32, func(p *types.Params, v uint64) {
			p.DisputeWindow = v
			p.AuditResolveTimeout = 1 << 32
			p.Stake.UnbondingSeconds = 1 << 32
			if p.EffectiveMinerPruneBlocks() < v {
				p.MinerPruneBlocks = v
			}
		}},
		{"quorum", "audit_min_quorum", "", 1<<31 - 1, func(p *types.Params, v uint64) { p.AuditMinQuorum = v }},
		{"expiry", "job_expiry_blocks", "", 10000000, func(p *types.Params, v uint64) { p.JobExpiryBlocks = v }},
		// G16: below the compiled expiry the default job_expiry_blocks = 0 selects.
		{"early_expiry", "job_early_expiry_blocks", "", types.JobExpiryFallbackBlocks - 1, func(p *types.Params, v uint64) { p.JobEarlyExpiryBlocks = v }},
		{"work_size", "work_committee_size", "", 15, func(p *types.Params, v uint64) { p.WorkCommitteeSize = v }},
		{"audit_size", "audit_committee_draw_size", "", 64, func(p *types.Params, v uint64) { p.AuditCommitteeDrawSize = v }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, value := range []uint64{0, tc.cap - 1, tc.cap} {
				p := types.DefaultParams()
				tc.set(&p, value)
				switch {
				case value == 0 && tc.zero != "":
					require.ErrorContains(t, p.Validate(), tc.zero, "value 0")
				case tc.name == "dispute" && value == tc.cap:
					require.ErrorContains(t, p.Validate(), "audit_resolve_timeout > dispute_window")
				case tc.name == "dispute" && value > longestDispute:
					require.ErrorContains(t, p.Validate(), "outlasts stake.unbonding_seconds", "value %d", value)
				default:
					require.NoError(t, p.Validate(), "value %d", value)
				}
			}
			if tc.name == "dispute" && longestDispute < tc.cap {
				// Below its conversion bound, the window is bounded by the queue: the longest one it outlasts is
				// accepted, one block more is refused.
				p := types.DefaultParams()
				tc.set(&p, longestDispute)
				require.NoError(t, p.Validate(), "value %d", longestDispute)
				tc.set(&p, longestDispute+1)
				require.ErrorContains(t, p.Validate(), "outlasts stake.unbonding_seconds", "value %d", longestDispute+1)
			}
			for _, value := range []uint64{tc.cap + 1, math.MaxInt64, 1 << 63, math.MaxUint64} {
				p := types.DefaultParams()
				tc.set(&p, value)
				if tc.name == "dispute" {
					p.AuditResolveTimeout = math.MaxUint64
				}
				require.ErrorContains(t, p.Validate(), tc.field, "value %d", value)
			}
		})
	}
}
