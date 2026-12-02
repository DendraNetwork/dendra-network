package keeper_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestUpdateMinerKeepsAccounting(t *testing.T) {
	for _, fields := range []string{"neither", "region", "operator", "both"} {
		t.Run(fields, func(t *testing.T) {
			f := initFixture(t)
			owner := ssAddr20(t, f, "account-owner")
			operator := ssAddr20(t, f, "account-operator")
			id := deriveIDFor(t, f, owner)
			before := types.Miner{
				Creator: owner, MinerId: id, Operator: operator, Region: "east", Stake: 1234,
				Demand: 4567, SubsidyClaimed: 890, EncPubkey: strings.Repeat("ab", 32), VrfPubkey: strings.Repeat("cd", 32),
			}
			require.NoError(t, f.keeper.Miner.Set(f.ctx, id, before))
			msg := &types.MsgUpdateMiner{Creator: owner, MinerId: id}
			want := before
			if fields == "region" || fields == "both" {
				msg.Region, want.Region = "west", "west"
			}
			if fields == "operator" || fields == "both" {
				msg.Operator = ssAddr20(t, f, "replacement-operator")
				want.Operator = msg.Operator
				msg.Stake = before.Stake
			}
			_, err := keeper.NewMsgServerImpl(f.keeper).UpdateMiner(f.ctx, msg)
			require.NoError(t, err)
			got, err := f.keeper.Miner.Get(f.ctx, id)
			require.NoError(t, err)
			require.Equal(t, want, got, "an update changes only supplied operator and region")
		})
	}
}
