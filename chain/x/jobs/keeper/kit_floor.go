package keeper

import (
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// kitFloorAt is the kit floor in force at height h (R151): the announced `next_min_kit_version` from
// `next_min_kit_version_height` on, `min_kit_version` before. It is the one function every site that
// applies the floor reads: the presence proof and the commit.
func kitFloorAt(p types.Params, h uint64) uint64 {
	if p.NextMinKitVersion > 0 && h >= p.NextMinKitVersionHeight {
		return p.NextMinKitVersion
	}
	return p.MinKitVersion
}

// kitFloorAllows refuses a declared kit below the floor in force at h. A message without the field
// reads 0 and is refused under any floor above 0: that is the honest kit that missed an update, the
// target. The field is declared, not proven: a kit that lies passes, the floor only stops an honest kit
// that missed an update.
func kitFloorAllows(p types.Params, h, kit uint64) error {
	if floor := kitFloorAt(p, h); floor > 0 && kit < floor {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"kit_version %d is "+types.KitFloorRefusalMarker+": the kit floor in force at height %d is %d (min_kit_version, or next_min_kit_version from next_min_kit_version_height)",
			kit, h, floor)
	}
	return nil
}

// raiseNotBefore is the first height at which a raise of the kit floor voted at h under the parameters in
// force `old` may take effect: h plus their notice, and never below what an earlier vote promised
// (`kit_floor_raise_not_before`). UpdateParams writes it into the new parameters, so lowering the notice
// takes effect only once the former notice has run out, even across two votes of one block.
func raiseNotBefore(old types.Params, h uint64) uint64 {
	end := h + old.MinKitFloorNoticeBlocks
	if end < h {
		end = ^uint64(0)
	}
	if old.KitFloorRaiseNotBefore > end {
		end = old.KitFloorRaiseNotBefore
	}
	return end
}

// kitFloorChangeAllowed refuses a parameter change voted at height h that raises the kit floor in force
// at any height of [h, h + notice), where notice is the `min_kit_floor_notice_blocks` of the parameters
// in force: the notice already promised to the operators, which the same vote cannot shorten. Lowering
// the floor stays immediate; raising it goes through `next_min_kit_version` at a height at least the
// notice away; folding an announced floor into `min_kit_version` once it is in force changes nothing.
//
// Both floors are step functions with at most one step each, so comparing them at h and at each step
// inside the window compares them at every height of the window.
func kitFloorChangeAllowed(old, proposed types.Params, h uint64) error {
	end := raiseNotBefore(old, h)
	points := []uint64{h}
	for _, step := range []uint64{old.NextMinKitVersionHeight, proposed.NextMinKitVersionHeight} {
		if step > h && step < end {
			points = append(points, step)
		}
	}
	for _, x := range points {
		if before, after := kitFloorAt(old, x), kitFloorAt(proposed, x); after > before {
			return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
				"the kit floor at height %d would rise from %d to %d inside the notice of %d blocks (or the one an earlier vote promised): announce it with next_min_kit_version at a height >= %d",
				x, before, after, old.MinKitFloorNoticeBlocks, end)
		}
	}
	return nil
}
