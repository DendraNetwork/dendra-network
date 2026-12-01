package types_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// NashMinStake is the one computation of the deterrence guard's own stake, read by the draw
// (keeper/stake.go::coversJob, through keeper/stake.go::nashMinStake) and by Params.Validate: the smallest S with
// audit_sample_bps x slash_leak_bps x S > (10000 - audit_sample_bps) x 10000 x fee, or MaxUint64 when no stake
// can satisfy it.
func TestNashMinStake(t *testing.T) {
	at := func(a, l uint64) types.Params { return types.Params{AuditSampleBps: a, SlashLeakBps: l} }
	r189 := at(2000, 8000)
	require.Equal(t, uint64(5_000_001), r189.NashMinStake(1_000_000), "5 x fee + 1")
	require.Equal(t, uint64(19_999_996), r189.NashMinStake(3_999_999))
	require.Equal(t, uint64(20_000_001), r189.NashMinStake(4_000_000))
	require.Equal(t, uint64(1), r189.NashMinStake(0), "strict: a stake of 0 covers nothing")
	require.Equal(t, uint64(8989), at(1000, 8000).NashMinStake(799))
	require.Equal(t, uint64(0), at(10000, 8000).NashMinStake(1_000_000), "everything is audited")
	require.Equal(t, uint64(math.MaxUint64), at(0, 8000).NashMinStake(1), "no audit: no stake covers")
	require.Equal(t, uint64(math.MaxUint64), at(2000, 0).NashMinStake(1), "no slash: no stake covers")
	require.Equal(t, uint64(math.MaxUint64), r189.NashMinStake(math.MaxUint64), "beyond 64 bits: no stake covers")
}
