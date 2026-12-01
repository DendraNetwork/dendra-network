package keeper

import (
	"bytes"
	"context"
	"errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
)

func (k msgServer) SlashMiner(ctx context.Context, msg *types.MsgSlashMiner) (*types.MsgSlashMinerResponse, error) {
	creatorBz, err := k.addressCodec.StringToBytes(msg.Creator)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, "invalid creator address")
	}
	// A manual slash is reserved to the module authority (governance). The bond is escrowed in real
	// coins, so an ungated slash would let anyone destroy an honest miner's bond (grief). The
	// legitimate, automatic slash goes through the committee path (verify/settle/finalize) and is
	// determined by the on-chain commits, not by the caller.
	if !bytes.Equal(k.GetAuthority(), creatorBz) {
		return nil, errorsmod.Wrap(types.ErrInvalidSigner, "slash-miner is reserved to the authority (gov)")
	}

	miner, err := k.Miner.Get(ctx, msg.MinerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "miner not found")
		}
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}

	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}

	// Slash slash_leak_bps (80 %) of the stake; the amount feeds the Treasury, which funds compensation.
	// Because the bond is escrowed in real coins at create-miner, reducing `Stake` removes a real
	// amount from what is refundable (delete-miner only returns the remainder), and the slashed coins
	// stay in the module account. The slash therefore has a bankable effect beyond a counter change.
	// Epoch 16: a slash voted by governance names no job, and it reaches the whole unbonding queue of the
	// miner (fault height 0): the proposal's voting period must not be a window to withdraw out of it.
	if err := k.slashMiner(ctx, &miner, minerSlash{bps: params.SlashLeakBps, key: miner.MinerId, faultHeight: 0, faultKnown: true}); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}

	return &types.MsgSlashMinerResponse{}, nil
}
