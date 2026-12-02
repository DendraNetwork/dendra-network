package types_test

import (
	"math"
	"math/bits"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

func FuzzParamsArithmetic(f *testing.F) {
	p := types.DefaultParams()
	f.Add(p.ReserveReleaseBps, p.WorkSplitBps, p.AvailSplitBps, p.WorkGateBps, p.EpochBlocks)
	f.Add(uint64(0), uint64(0), uint64(0), uint64(0), uint64(0))
	for _, x := range []uint64{0, 1, 9999, 10000, 10001, 99999, 100000, 100001, 1<<32 - 1, 1 << 32, 1<<32 + 1, math.MaxUint64} {
		f.Add(x, p.WorkSplitBps, p.AvailSplitBps, p.WorkGateBps, p.EpochBlocks)
		f.Add(p.ReserveReleaseBps, x, p.AvailSplitBps, p.WorkGateBps, p.EpochBlocks)
		f.Add(p.ReserveReleaseBps, p.WorkSplitBps, x, p.WorkGateBps, p.EpochBlocks)
		f.Add(p.ReserveReleaseBps, p.WorkSplitBps, p.AvailSplitBps, x, p.EpochBlocks)
		f.Add(p.ReserveReleaseBps, p.WorkSplitBps, p.AvailSplitBps, p.WorkGateBps, x)
	}
	f.Add(p.ReserveReleaseBps, uint64(math.MaxUint64), uint64(1), p.WorkGateBps, p.EpochBlocks)
	f.Fuzz(func(t *testing.T, release, work, avail, gate, epoch uint64) {
		p := types.NewParams(release, work, avail, gate, epoch)
		if p.Validate() != nil {
			return
		}
		// x/emission/keeper/emission.go::EpochRelease subtracts both shares
		// from the release. Check the sum with carry before calling it.
		sum, carry := bits.Add64(work, avail, 0)
		if carry != 0 || sum > 10000 {
			t.Fatalf("accepted unsafe split: work=%d avail=%d carry=%d", work, avail, carry)
		}
		// x/emission/keeper/emission.go::mulBps multiplies before dividing.
		// The monetary domain is the 10 million DNDR supply in app/fixed_supply_test.go.
		const supply = uint64(10_000_000_000_000)
		for _, rate := range []uint64{release, work, avail, gate} {
			if hi, _ := bits.Mul64(supply, rate); hi != 0 {
				t.Fatalf("accepted overflowing rate %d", rate)
			}
		}
		result := keeper.EpochRelease(supply, supply, keeper.Params{ReserveReleaseBps: release, WorkSplitBps: work, AvailSplitBps: avail, WorkGateBps: gate})
		if result.Released > supply || result.NewReserve != supply-result.Released || result.Work+result.Avail+result.Security != result.Released {
			t.Fatalf("release violates conservation: %+v", result)
		}
		// x/emission/keeper/epoch.go::RunEpoch uses h-last after h>=last.
		// Validate's 2^32 bound also makes the period fit a signed height.
		if epoch > 1<<32 || int64(epoch) < 0 {
			t.Fatalf("accepted unsafe epoch %d", epoch)
		}
	})
}
