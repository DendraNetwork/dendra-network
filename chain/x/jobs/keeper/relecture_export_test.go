package keeper

import (
	"context"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Review hooks (relecture s4-mise), compiled by go test only.

// RunAvailabilitySlashForReview runs the availability slash pass of one epoch.
func (k Keeper) RunAvailabilitySlashForReview(ctx context.Context, epoch int64, p types.Params) error {
	return k.runAvailabilitySlash(ctx, epoch, p)
}

// DeriveCommitteeForReview runs the live work draw of a job.
func (k Keeper) DeriveCommitteeForReview(ctx context.Context, jobID string, size int) ([]string, error) {
	return k.deriveCommitteeOrdered(ctx, jobID, size)
}
