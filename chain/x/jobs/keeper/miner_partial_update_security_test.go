package keeper_test

import (
	"strings"
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestUpdateMinerPreservesOmittedStrings(t *testing.T) {
	for _, tc := range []struct {
		name, operator, region string
	}{
		{"region_only", "", "west"},
		{"operator_only", "new", ""},
		{"both_omitted", "", ""},
		{"both_set", "new", "west"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			owner, err := f.addressCodec.BytesToString([]byte(strings.Repeat("a", 20)))
			require.NoError(t, err)
			operator, err := f.addressCodec.BytesToString([]byte(strings.Repeat("b", 20)))
			require.NoError(t, err)
			newOperator, err := f.addressCodec.BytesToString([]byte(strings.Repeat("c", 20)))
			require.NoError(t, err)
			id := deriveIDFor(t, f, owner)
			_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{
				Creator: owner, MinerId: id, Operator: operator, Region: "east", Stake: 1000,
				EncPubkey: strings.Repeat("ab", 32), VrfPubkey: strings.Repeat("cd", 32),
			})
			require.NoError(t, err)
			before, err := f.keeper.Miner.Get(f.ctx, id)
			require.NoError(t, err)
			msg := &types.MsgUpdateMiner{Creator: owner, MinerId: id, Region: tc.region}
			if tc.operator != "" {
				msg.Operator = newOperator
			}
			// Exercise the same omitted fields that a protobuf client sends.
			wire, err := proto.Marshal(msg)
			require.NoError(t, err)
			decoded := &types.MsgUpdateMiner{}
			require.NoError(t, proto.Unmarshal(wire, decoded))
			_, err = srv.UpdateMiner(f.ctx, decoded)
			require.NoError(t, err)
			after, err := f.keeper.Miner.Get(f.ctx, id)
			require.NoError(t, err)
			want := before
			if tc.operator != "" {
				want.Operator = newOperator
			}
			if tc.region != "" {
				want.Region = tc.region
			}
			require.Equal(t, want, after)

			// The operator is distinct from the owner; partial updates keep owner authorization.
			_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: after.Operator, MinerId: id, Region: "other"})
			require.ErrorIs(t, err, sdkerrors.ErrUnauthorized)
			unchanged, err := f.keeper.Miner.Get(f.ctx, id)
			require.NoError(t, err)
			require.Equal(t, after, unchanged)
		})
	}
}
