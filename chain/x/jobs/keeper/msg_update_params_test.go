package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestMsgUpdateParams(t *testing.T) {
	f := initFixture(t)
	ms := keeper.NewMsgServerImpl(f.keeper)

	params := keeper.OptimisticOverlay(keeper.RedundantTestParams())
	require.NoError(t, f.keeper.Params.Set(f.ctx, params))

	authorityStr, err := f.addressCodec.BytesToString(f.keeper.GetAuthority())
	require.NoError(t, err)

	// Invariant #8, hostile params: a work_gate_bps high enough to make Sybil washing profitable (>= 26667 at
	// the default split), so the runtime guard must refuse the update (anti-drain on emission).
	hostileParams := keeper.OptimisticOverlay(keeper.RedundantTestParams())
	hostileParams.WorkGateBps = 26667
	// The kit floor (R151): a zero notice would let a vote raise the floor in its own block. The stake group
	// is present, so the refusal is the notice's (types/params.go::validateModelWave).
	zeroNotice := keeper.OptimisticOverlay(keeper.RedundantTestParams())
	noStake := keeper.OptimisticOverlay(keeper.RedundantTestParams())
	noStake.Stake = nil
	zeroNotice.MinKitFloorNoticeBlocks = 0

	// default params
	testCases := []struct {
		name      string
		input     *types.MsgUpdateParams
		expErr    bool
		expErrMsg string
	}{
		{
			name: "invalid authority",
			input: &types.MsgUpdateParams{
				Authority: "invalid",
				Params:    params,
			},
			expErr:    true,
			expErrMsg: "invalid authority",
		},
		{
			// Epoch 16: a set without the stake group is refused, since its absent caps would read as zero
			// (types/params_stake.go::validateEpoch16). An empty set is in mode 0, which Validate refuses first
			// since G160, so the case takes a valid set and removes its stake group.
			name: "params without the stake group refused",
			input: &types.MsgUpdateParams{
				Authority: authorityStr,
				Params:    noStake,
			},
			expErr:    true,
			expErrMsg: "stake is required",
		},
		{
			name: "zero kit floor notice refused",
			input: &types.MsgUpdateParams{
				Authority: authorityStr,
				Params:    zeroNotice,
			},
			expErr:    true,
			expErrMsg: "min_kit_floor_notice_blocks",
		},
		{
			name: "all good",
			input: &types.MsgUpdateParams{
				Authority: authorityStr,
				Params:    params,
			},
			expErr: false,
		},
		{
			name: "invariant #8 violated (work_gate too high -> wash +EV)",
			input: &types.MsgUpdateParams{
				Authority: authorityStr,
				Params:    hostileParams,
			},
			expErr:    true,
			expErrMsg: "invariant #8",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ms.UpdateParams(f.ctx, tc.input)

			if tc.expErr {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.expErrMsg)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
