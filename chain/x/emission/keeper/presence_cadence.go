package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
)

// PresenceEpochBlocks is what x/jobs reads before it accepts its own params (its MsgUpdateParams): the
// emission epoch in blocks, and whether these params pay GPU presence (types.Params.GPUPresencePaid). The
// two modules must agree on the cadence of the availability challenges that measure it (R169,
// x/jobs/types::CheckPresenceCadence). No params in store: no epoch and nothing paid.
func (k Keeper) PresenceEpochBlocks(ctx context.Context) (uint64, bool, error) {
	p, err := k.Params.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return p.EpochBlocks, p.GPUPresencePaid(), nil
}

// PresenceWindowStart is what x/jobs dates its count of availability challenges by: the height of the last
// emission epoch, paid or not (LastEpoch), the start of the presence window now open. None yet: 0.
func (k Keeper) PresenceWindowStart(ctx context.Context) (uint64, error) {
	last, err := k.LastEpoch.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0, nil
	}
	return last, err
}
