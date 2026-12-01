package keeper

import (
	"context"
	"errors"
	"math"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// maxJudgeWeightEntries bounds one list: a judge per entry, and the jury pool is drawn from far fewer
// judges than this. A bound keeps one transaction from writing unbounded state on a chain whose
// blocks carry no gas limit.
const maxJudgeWeightEntries = 1000

// requireJudgeSigner refuses every account but `judge_weights_signer`, and everyone while it is empty.
func (k msgServer) requireJudgeSigner(ctx context.Context, signer string) error {
	if _, err := k.addressCodec.StringToBytes(signer); err != nil {
		return errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid signer address")
	}
	p, err := k.Params.Get(ctx)
	if err != nil {
		return errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if p.JudgeWeightsSigner == "" || signer != p.JudgeWeightsSigner {
		return errorsmod.Wrap(sdkerrors.ErrUnauthorized, "only judge_weights_signer may post judge weights or trap roots")
	}
	return nil
}

// maxPostablePeriod is the highest period a weight list or a trap root may name in this block: its height plus
// one emission epoch (G155). The service posts for the next boundary, the first multiple of epoch_blocks above the
// height it read (x/emission/keeper/epoch.go::RunEpoch runs the presence epoch, which pays the judges, at
// h % epoch_blocks == 0), so an honest period is at most that height plus epoch_blocks, and the block that includes
// it is no lower. Without the bound, one period far ahead, signed by a stolen key or by a service a node lied to,
// made every later list refused (a period must be above the last), and the weighted pay read that list until an
// upgrade, or a vote leaving the weighted mode. With it, the last period posted is never more than one epoch above
// the block that wrote it: once the key stops, or a vote names another signer, an honest list goes in again within
// one epoch. Until it does, the pay still reads the last list (judge_pay.go::TakeJudgeSeats), whoever signed it.
//
// No bound, no period: an epoch_blocks of 0 (PresenceEpochBlocks reports absent emission params so), a height
// of 0 or below, unreadable emission params and a keeper built without x/emission refuse every period.
func (k msgServer) maxPostablePeriod(ctx context.Context) (uint64, error) {
	if k.emissionKeeper == nil {
		return 0, errorsmod.Wrap(sdkerrors.ErrLogic, "no emission module: the period cannot be bounded")
	}
	epochBlocks, _, err := k.emissionKeeper.PresenceEpochBlocks(ctx)
	if err != nil {
		return 0, errorsmod.Wrap(sdkerrors.ErrLogic, "emission params unreadable: the period cannot be bounded")
	}
	if epochBlocks == 0 {
		return 0, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "epoch_blocks is 0: the period cannot be bounded")
	}
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	if h <= 0 {
		return 0, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "block height %d: the period cannot be bounded", h)
	}
	// Params.Validate of x/emission caps epoch_blocks at 2^32, so the sum cannot wrap; saturate all the same.
	if epochBlocks > math.MaxUint64-uint64(h) {
		return math.MaxUint64, nil
	}
	return uint64(h) + epochBlocks, nil
}

// checkPeriod refuses a period of 0 and a period above maxPostablePeriod.
func (k msgServer) checkPeriod(ctx context.Context, period uint64) error {
	if period == 0 {
		return errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "period must be above 0")
	}
	maxPeriod, err := k.maxPostablePeriod(ctx)
	if err != nil {
		return err
	}
	if period > maxPeriod {
		return errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "period %d is above the height plus one emission epoch (%d)", period, maxPeriod)
	}
	return nil
}

// PostJudgeWeights records the weight list of one period (G40, weighted pay). The period must be above
// the last one posted, so a list is written once and never replaced, and the last one is the one the
// pay reads; it may not be above the height plus one emission epoch (maxPostablePeriod). Each entry
// names a judge once, with a weight from 0 to 10000. The judges need not be registered: the list is the
// scorer's statement, and the pay reads the registry at its own time.
func (k msgServer) PostJudgeWeights(ctx context.Context, msg *types.MsgPostJudgeWeights) (*types.MsgPostJudgeWeightsResponse, error) {
	if err := k.requireJudgeSigner(ctx, msg.Signer); err != nil {
		return nil, err
	}
	if err := k.checkPeriod(ctx, msg.Period); err != nil {
		return nil, err
	}
	last, err := k.JudgeWeightsPeriod.Get(ctx)
	if err != nil && !errors.Is(err, collections.ErrNotFound) {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if msg.Period <= last {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "period %d is not above the last period posted (%d): a list is written once", msg.Period, last)
	}
	if len(msg.Entries) > maxJudgeWeightEntries {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "%d entries > %d", len(msg.Entries), maxJudgeWeightEntries)
	}
	seen := make(map[string]bool, len(msg.Entries))
	for _, e := range msg.Entries {
		if e.MinerId == "" || seen[e.MinerId] {
			return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "each entry names one judge, once")
		}
		if e.WeightBps > 10000 {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "weight of %s is %d > 10000", e.MinerId, e.WeightBps)
		}
		seen[e.MinerId] = true
	}
	for _, e := range msg.Entries {
		if err := k.JudgeWeights.Set(ctx, collections.Join(msg.Period, e.MinerId), e.WeightBps); err != nil {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
	}
	if err := k.JudgeWeightsPeriod.Set(ctx, msg.Period); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("judge_weights_posted",
		sdk.NewAttribute("period", strconv.FormatUint(msg.Period, 10)),
		sdk.NewAttribute("entries", strconv.Itoa(len(msg.Entries))),
	))
	return &types.MsgPostJudgeWeightsResponse{}, nil
}

// PostTrapRoot publishes the root of one period's traps ahead of the period, once. No consensus
// decision reads it: it exists so that anyone can recompute every weight once the traps are
// published. The period has the bound of a list (maxPostablePeriod): without it, a stolen key took
// the root of every period to come, one transaction each, and no honest root went in after a new
// signer was named.
func (k msgServer) PostTrapRoot(ctx context.Context, msg *types.MsgPostTrapRoot) (*types.MsgPostTrapRootResponse, error) {
	if err := k.requireJudgeSigner(ctx, msg.Signer); err != nil {
		return nil, err
	}
	if err := k.checkPeriod(ctx, msg.Period); err != nil {
		return nil, err
	}
	if !types.IsLowerHex(msg.Root, types.VerdictSealHexLen) {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "root must be 64 lowercase hex characters (sha256)")
	}
	has, err := k.JudgeTrapRoots.Has(ctx, msg.Period)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if has {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "the trap root of this period is already published")
	}
	if err := k.JudgeTrapRoots.Set(ctx, msg.Period, msg.Root); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("judge_trap_root_posted",
		sdk.NewAttribute("period", strconv.FormatUint(msg.Period, 10)),
		sdk.NewAttribute("root", msg.Root),
	))
	return &types.MsgPostTrapRootResponse{}, nil
}
