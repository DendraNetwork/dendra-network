package keeper_test

import (
	"math"
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestAvailabilityDeadlineAtHeightLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		height   int64
		deadline uint64
		late     bool
	}{
		{"near_limit", math.MaxInt64 - 1, 1 << 32, false},
		{"at_limit", math.MaxInt64, 1 << 32, false},
		{"deadline_inclusive", 105, 5, false},
		{"past_deadline", 106, 5, true},
		{"boundary_before_roll", 200, 99, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			p := keeper.RedundantTestParams()
			p.AvailEpochBlocks, p.AvailDeadlineBlocks = 100, tc.deadline
			keeper.RequireValidButForTheMode(t, p)
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			owner, err := f.addressCodec.BytesToString([]byte(strings.Repeat("d", 20)))
			require.NoError(t, err)
			id := deriveIDFor(t, f, owner)
			srv := keeper.NewMsgServerImpl(f.keeper)
			_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: owner, MinerId: id, Stake: 1000})
			require.NoError(t, err)
			require.NoError(t, f.keeper.AvailChallenge.Set(f.ctx, "current"))
			ctx := sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(tc.height)
			_, err = srv.ProveAvailability(ctx, &types.MsgProveAvailability{Creator: owner, MinerId: id, Challenge: "current"})
			if tc.late {
				require.ErrorContains(t, err, "too late")
			} else {
				require.NoError(t, err)
				q, err := keeper.NewQueryServerImpl(f.keeper).GetAvailChallenge(ctx, &types.QueryGetAvailChallengeRequest{})
				require.NoError(t, err)
				present, err := f.keeper.MinerLastPresentEpoch.Get(ctx, id)
				require.NoError(t, err)
				require.Equal(t, uint64(q.Epoch), present)
			}
		})
	}
}
