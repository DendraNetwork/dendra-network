package keeper

import (
	"context"
	"errors"
	"math"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	coinmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

func (k msgServer) ClaimSubsidy(ctx context.Context, msg *types.MsgClaimSubsidy) (*types.MsgClaimSubsidyResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}

	miner, err := k.Miner.Get(ctx, msg.MinerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "miner not found")
		}
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	// Only the miner's operator may claim its subsidy. Otherwise a third party could exhaust a
	// competitor's quota (driving SubsidyClaimed to the cap) while that competitor receives nothing.
	if msg.Creator != miner.Operator {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "only the miner operator may claim its subsidy")
	}

	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}

	// The subsidy is gated by non-recoverable demand: cap = work_gate * demand.
	capAmount := coinmath.NewIntFromUint64(miner.Demand).
		Mul(coinmath.NewIntFromUint64(params.WorkGateBps)).QuoRaw(10000)
	// The cumulative claim counter is uint64; saturate its cap before converting or paying.
	subsidyCap := uint64(math.MaxUint64)
	if capAmount.IsUint64() {
		subsidyCap = capAmount.Uint64()
	}
	if subsidyCap <= miner.SubsidyClaimed {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "nothing to claim (cap reached or demand is zero)")
	}
	pay := subsidyCap - miner.SubsidyClaimed

	// Pay in real coins from the emission WorkPool rather than incrementing a counter. PayWork returns
	// the amount actually paid (less than `pay` when the pool is short), so SubsidyClaimed and MinerPaid
	// are credited only with what was paid; the remainder stays claimable in a later epoch.
	payeeBz, err := k.addressCodec.StringToBytes(PayeeOf(miner))
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid payee address")
	}
	paid, err := k.emissionKeeper.PayWork(ctx, sdk.AccAddress(payeeBz), pay)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if paid == 0 {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "emission work pool is empty -- retry after the next epoch")
	}
	miner.SubsidyClaimed += paid
	if err := k.Miner.Set(ctx, miner.MinerId, miner); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}

	pools, err := k.Pools.Get(ctx)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			pools = types.Pools{}
		} else {
			return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
		}
	}
	pools.MinerPaid += paid
	if err := k.Pools.Set(ctx, pools); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}

	return &types.MsgClaimSubsidyResponse{}, nil
}
