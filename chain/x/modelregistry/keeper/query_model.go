package keeper

import (
	"context"
	"errors"

	"cosmossdk.io/collections"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// Model returns a registered model by its id.
func (q queryServer) Model(ctx context.Context, req *types.QueryModelRequest) (*types.QueryModelResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	m, err := q.k.Models.Get(ctx, req.Id)
	if err != nil {
		if errors.Is(err, collections.ErrNotFound) {
			return nil, status.Error(codes.NotFound, "unknown model")
		}
		return nil, status.Error(codes.Internal, "internal error")
	}
	return &types.QueryModelResponse{Model: m}, nil
}

// Models lists every registered model.
func (q queryServer) Models(ctx context.Context, req *types.QueryModelsRequest) (*types.QueryModelsResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	var models []types.Model
	if err := q.k.Models.Walk(ctx, nil, func(_ string, m types.Model) (bool, error) {
		models = append(models, m)
		return false, nil
	}); err != nil {
		return nil, status.Error(codes.Internal, "internal error")
	}
	return &types.QueryModelsResponse{Models: models}, nil
}

// CurrentModels lists, at a height, the text and image models active there (sorted by id) and the judge
// and embedding models in force (`CurrentOfKind`), each with the total size of its artifacts. The kit and
// the gateway read it to know what to download and what a job will be frozen on.
func (q queryServer) CurrentModels(ctx context.Context, req *types.QueryCurrentModelsRequest) (*types.QueryCurrentModelsResponse, error) {
	if req == nil || req.Height < 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	h := req.Height
	if h == 0 {
		h = sdk.UnwrapSDKContext(ctx).BlockHeight()
	}
	resp := &types.QueryCurrentModelsResponse{Height: h}
	if err := q.k.Models.Walk(ctx, nil, func(_ string, m types.Model) (bool, error) {
		if types.IsWorkKind(m.Kind) && m.ActiveAt(h) {
			resp.Work = append(resp.Work, types.CurrentModel{Model: m, TotalSizeBytes: m.TotalSizeBytes()})
		}
		return false, nil
	}); err != nil {
		return nil, status.Error(codes.Internal, "internal error")
	}
	if m, ok := q.k.CurrentOfKind(ctx, types.ModelKind_MODEL_KIND_JUDGE, h); ok {
		resp.Judge = &types.CurrentModel{Model: m, TotalSizeBytes: m.TotalSizeBytes()}
	}
	if m, ok := q.k.CurrentOfKind(ctx, types.ModelKind_MODEL_KIND_EMBEDDING, h); ok {
		resp.Embedder = &types.CurrentModel{Model: m, TotalSizeBytes: m.TotalSizeBytes()}
	}
	return resp, nil
}
