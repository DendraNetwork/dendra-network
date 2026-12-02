package keeper

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"cosmossdk.io/collections"
	errorsmod "cosmossdk.io/errors"
	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// servedList builds the list of models a miner serves from the ids it declares at height h.
//
// The list is bounded by `max_served_models` (0 declares nothing), sorted by id, without a duplicate,
// and every id must be declarable in the registry at h: registered, not revoked, not past its sunset. A
// model announced and not active yet is declarable, so the kit can declare it while it preloads it.
// `since_height` is the chain's: an id already in `prev` keeps its date, an id added is dated h. The
// date is what keeps a model added after a job's pool anchor out of that job's draws (`servesAt`).
func (k msgServer) servedList(ctx context.Context, params types.Params, prev []types.ServedModel, ids []string, h int64) ([]types.ServedModel, error) {
	if uint64(len(ids)) > params.MaxServedModels {
		return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
			"%d models declared, max_served_models is %d", len(ids), params.MaxServedModels)
	}
	since := make(map[string]int64, len(prev))
	for _, s := range prev {
		since[s.ModelId] = s.SinceHeight
	}
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	out := make([]types.ServedModel, 0, len(sorted))
	for i, id := range sorted {
		if i > 0 && sorted[i-1] == id {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest, "model %q declared twice", id)
		}
		if !k.modelRegistryKeeper.Declarable(ctx, id, h) {
			return nil, errorsmod.Wrapf(sdkerrors.ErrInvalidRequest,
				"model %q is not registered, or is revoked or past its sunset", id)
		}
		s, kept := since[id]
		if !kept {
			s = h
		}
		out = append(out, types.ServedModel{ModelId: id, SinceHeight: s})
	}
	return out, nil
}

// servesAt reports whether the miner listed model `id` at or before the pool anchor `freeze`. An empty
// id is never served: a filter on an empty id is never read as "every miner".
func servesAt(m types.Miner, id string, freeze uint64) bool {
	if id == "" {
		return false
	}
	for _, s := range m.Served {
		if s.ModelId == id {
			return s.SinceHeight >= 0 && uint64(s.SinceHeight) <= freeze
		}
	}
	return false
}

// SetServedModels replaces the list of models a miner serves. The operator signs it, like the commits
// and the presence proofs it goes with.
func (k msgServer) SetServedModels(ctx context.Context, msg *types.MsgSetServedModels) (*types.MsgSetServedModelsResponse, error) {
	if _, err := k.addressCodec.StringToBytes(msg.Creator); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrInvalidAddress, fmt.Sprintf("invalid signer address: %s", err))
	}
	miner, err := k.Miner.Get(ctx, msg.MinerId)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, errorsmod.Wrap(sdkerrors.ErrKeyNotFound, "unknown miner")
		}
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	if msg.Creator != miner.Operator {
		return nil, errorsmod.Wrap(sdkerrors.ErrUnauthorized, "only the miner's operator may set its served models")
	}
	params, err := k.Params.Get(ctx)
	if err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, "module parameters unreadable (fail-closed refusal)")
	}
	served, err := k.servedList(ctx, params, miner.Served, msg.ModelIds, sdk.UnwrapSDKContext(ctx).BlockHeight())
	if err != nil {
		return nil, err
	}
	miner.Served = served
	if err := k.Miner.Set(ctx, miner.MinerId, miner); err != nil {
		return nil, errorsmod.Wrap(sdkerrors.ErrLogic, err.Error())
	}
	return &types.MsgSetServedModelsResponse{}, nil
}
