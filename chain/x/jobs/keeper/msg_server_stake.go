package keeper

import (
	"context"
	"errors"
	"math/bits"
	"strconv"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// stakeOwner loads the miner a stake message names and refuses any signer other than its creator: the
// address the id derives from, which paid the bond and which the queue pays back. The operator key
// signs work, not money.
func (k msgServer) stakeOwner(ctx context.Context, creator, minerID string) (types.Miner, []byte, error) {
	bz, err := k.addressCodec.StringToBytes(creator)
	if err != nil {
		return types.Miner{}, nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}
	m, err := k.Miner.Get(ctx, minerID)
	if errors.Is(err, collections.ErrNotFound) {
		return types.Miner{}, nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "miner not found")
	}
	if err != nil {
		return types.Miner{}, nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if creator != m.Creator {
		return types.Miner{}, nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "only the miner's creator moves its stake")
	}
	return m, bz, nil
}

// AddStake moves coins from the creator to the module and adds them to the miner's own stake. It is
// the message the application's auto-stake sends (G62).
func (k msgServer) AddStake(ctx context.Context, msg *types.MsgAddStake) (*types.MsgAddStakeResponse, error) {
	if msg.Amount == 0 {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "amount must be above 0")
	}
	m, bz, err := k.stakeOwner(ctx, msg.Creator, msg.MinerId)
	if err != nil {
		return nil, err
	}
	sum, carry := bits.Add64(m.Stake, msg.Amount, 0)
	if carry != 0 {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, "stake would overflow")
	}
	coins := sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(msg.Amount)))
	if err := k.bankKeeper.SendCoinsFromAccountToModule(ctx, sdk.AccAddress(bz), types.ModuleName, coins); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInsufficientFunds, "add stake: "+err.Error())
	}
	if err := k.setMinerStake(ctx, msg.MinerId, &m, sum); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("stake_added",
		sdk.NewAttribute("miner_id", msg.MinerId),
		sdk.NewAttribute("amount_udndr", math.NewIntFromUint64(msg.Amount).String()),
		sdk.NewAttribute("stake_udndr", math.NewIntFromUint64(sum).String())))
	return &types.MsgAddStakeResponse{Stake: sum}, nil
}

// UnbondStake lowers the stake at once (the draws, the juries and presence stop counting it) and queues
// the amount for the creator. The queued amount stays slashable for every fault the miner was already
// committed to, and it is not paid while an open obligation that can reach it lasts
// (stake_queue.go::matureUnbonding). No obligation refuses the withdrawal itself: a miner that works always
// answers some live job, and the amount it withdraws stays in the queue, liable for every job frozen before.
// During the open phase a withdrawal under min_stake passes the registration cap first (below).
func (k msgServer) UnbondStake(ctx context.Context, msg *types.MsgUnbondStake) (*types.MsgUnbondStakeResponse, error) {
	m, _, err := k.stakeOwner(ctx, msg.Creator, msg.MinerId)
	if err != nil {
		return nil, err
	}
	// 0 < amount <= stake.
	if msg.Amount == 0 || msg.Amount > m.Stake {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "amount must be above 0 and at most the stake (%d)", m.Stake)
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "params unreadable: the unbonding delay cannot be read")
	}
	// The welcome bought out of the cap (G125, R209). A registration staked at min_stake takes no place in the
	// registration cap (registration_cap.go::admitRegistration); withdrawn under min_stake during the open
	// phase, its stake would leave it welcomed without one. Such a withdrawal is admitted as a registration
	// without stake is, before anything moves: it takes a place in the current window, or it is refused when
	// the window is full, and a valid card exempts it. An honest miner that had staked and withdraws under
	// min_stake enters the welcome: it takes a place like a newcomer. A withdrawal that stays at min_stake is
	// never counted, nor one from a stake already under it, and out of the phase, which welcomes nobody,
	// nothing is. An identity already admitted (welcomeAdmissionRecorded: it took its place, or entered while the
	// cap was off) takes no second place; an entry by card leaves no mark, so a card holder passes the cap again,
	// and its card exempts it again; an admission that cannot be read is no admission.
	now := blockUnix(ctx)
	if after := m.Stake - msg.Amount; openPhaseActive(params, now) && stakedOutOfCap(params, m.Stake) && !stakedOutOfCap(params, after) &&
		!k.welcomeAdmissionRecorded(ctx, msg.MinerId) {
		if err := k.admitRegistration(ctx, params, m.Creator, msg.MinerId, 0, now); err != nil {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
				"a withdrawal under min_stake %d during the open phase enters the welcome and takes a registration place, as a newcomer does: %s; wait for the next window to go under min_stake, or keep min_stake",
				params.MinStake, err.Error())
		}
	}
	sp := params.StakeOrZero()
	e, err := k.enqueueUnbonding(ctx, msg.MinerId, m.Creator, msg.Amount, sp.MaxUnbondingEntries, sp)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidRequest, err.Error())
	}
	if err := k.setMinerStake(ctx, msg.MinerId, &m, m.Stake-msg.Amount); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("stake_unbonding",
		sdk.NewAttribute("miner_id", msg.MinerId),
		sdk.NewAttribute("amount_udndr", math.NewIntFromUint64(msg.Amount).String()),
		sdk.NewAttribute("completion_time", strconv.FormatInt(e.CompletionTime, 10))))
	return &types.MsgUnbondStakeResponse{Stake: m.Stake, CompletionTime: e.CompletionTime}, nil
}
