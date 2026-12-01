package keeper

import "context"

// Test hooks for the live-job index (G99). Compiled by go test only, like export_test.go.

// OpenJobFeesForTest exposes stake.go::openJobFees, the walk every work draw and OpenJob's Nash guard read.
func (k Keeper) OpenJobFeesForTest(ctx context.Context, except string) (map[string]uint64, error) {
	return k.openJobFees(ctx, except)
}

// ObligationFreezeFloorForTest exposes stake_queue.go::obligationFreezeFloor, the walk of the end
// blocker's unbonding maturity.
func (k Keeper) ObligationFreezeFloorForTest(ctx context.Context, miners map[string]bool) (map[string]int64, error) {
	return k.obligationFreezeFloor(ctx, miners)
}
