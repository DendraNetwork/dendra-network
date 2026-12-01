package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// Presence returns the presence state and what an epoch would pay from it now: the GPU rate for
// gpu_stake_cap of own stake, decay applied, and the outflow cap from the current Reserve. On a chain
// that has never run the presence model the state is absent and both figures are computed from the
// launch factor, the one its first presence epoch would apply.
func (q queryServer) Presence(ctx context.Context, req *types.QueryPresenceRequest) (*types.QueryPresenceResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	p, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal error")
	}
	resp := &types.QueryPresenceResponse{}
	st, err := q.k.Presence.Get(ctx)
	switch {
	case err == nil:
		resp.State = &st
	case errors.Is(err, collections.ErrNotFound):
		st = types.PresenceState{FactorPpm: types.FactorOne}
	default:
		return nil, status.Error(codes.Internal, "internal error")
	}
	reserve, err := poolValue(ctx, q.k.Reserve)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal error")
	}
	pp := p.PresenceOrZero()
	resp.GpuRatePerEpochNow = gpuRate(pp, st.FactorPpm).Uint64()
	resp.OutflowCapPerEpochNow = outflowCap(reserve, pp).Uint64()
	return resp, nil
}
