package keeper

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// RequiredStake returns the stake an identity must hold, at a block time, for what it does (R273 f): a
// miner and an identity that both mines and judges need the miner's required stake (stake.go::requiredStake,
// the stake the work draw asks), a judge alone the judge's (stake.go::judgeRequiredStake, the stake the jury
// draw asks). Both follow the launch ramp, from open_phase.entry_stake_udndr at ramp_start_time to their
// minimum at ramp_end_time. at_time 0 reads the time of the last block. The answer is the chain's own rule,
// so that the kit never computes the ramp a second way.
func (q queryServer) RequiredStake(ctx context.Context, req *types.QueryRequiredStakeRequest) (*types.QueryRequiredStakeResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "invalid request")
	}
	p, err := q.k.Params.Get(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, "params unreadable")
	}
	now := req.AtTime
	if now == 0 {
		now = blockUnix(ctx)
	}
	var required, roleMin uint64
	switch req.Role {
	case types.StakeRole_STAKE_ROLE_MINER, types.StakeRole_STAKE_ROLE_BOTH:
		required, roleMin = requiredStake(p, now), p.MinStake
	case types.StakeRole_STAKE_ROLE_JUDGE:
		required, roleMin = judgeRequiredStake(p, now), judgeMinStake(p)
	default:
		return nil, status.Error(codes.InvalidArgument, "role must be miner, judge or both")
	}
	return &types.QueryRequiredStakeResponse{
		RequiredStakeUdndr: required,
		RoleMinStakeUdndr:  roleMin,
		AtTime:             now,
		OpenPhaseActive:    openPhaseActive(p, now),
	}, nil
}
