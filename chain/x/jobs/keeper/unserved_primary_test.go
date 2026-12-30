package keeper_test

import (
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	"github.com/stretchr/testify/require"
)

func TestUnservedPrimary(t *testing.T) {
	const job = "silentprimary"
	for _, path := range []string{"declaration", "expiry"} {
		t.Run(path, func(t *testing.T) {
			f, ctx, srv, client, ops := g8Fixture(t)
			acc := g8Acc(t, f, client)
			before := f.bank.balOf(acc).AmountOf("udndr").Int64()
			balances, stakes := g8Balances(t, f, ops), g8Stakes(t, f, ops)
			_, err := srv.OpenJob(ctx, &types.MsgOpenJob{Creator: client, JobId: job, Fee: 500, ModelId: omText})
			require.NoError(t, err)
			g8Optimistic(t, f, ctx)
			primary := g8Committee(t, f, ctx, job, ops)[0]
			require.NoError(t, f.keeper.MinerMissedDraws.Set(ctx, primary, 1))
			_, err = srv.SettleSemantic(ctx, &types.MsgSettleSemantic{Creator: ops[primary], JobId: job})
			require.ErrorContains(t, err, "primary commit missing")
			due := g8Due(t, f, ctx, job)
			if path == "declaration" {
				g16Arm(t, f, ctx, g16Early)
				_, refund, err := g16DeclareInBlock(t, f, srv, ctx, g16Open+g16Early, client, job)
				require.NoError(t, err)
				require.Equal(t, uint64(500), refund)
			}
			g8Expire(t, f, ctx, due)
			g8Refunded(t, f, ctx, job, acc, before, ops, balances, stakes)
			late := ctx.WithBlockHeight(due + 1)
			_, err = srv.SettleSemantic(late, &types.MsgSettleSemantic{Creator: client, JobId: job})
			require.ErrorContains(t, err, s6Returned)
			_, err = srv.SettlePay(late, &types.MsgSettlePay{Creator: client, JobId: job, Amount: 500})
			require.ErrorContains(t, err, s6Returned)
			_, err = srv.Payout(late, &types.MsgPayout{Creator: client, JobId: job})
			require.ErrorContains(t, err, "payout is disabled in optimistic mode")
			_, err = srv.FinalizeJob(late, &types.MsgFinalizeJob{Creator: client, JobId: job})
			require.ErrorContains(t, err, "finalize-job is disabled in optimistic mode")
			missed, err := f.keeper.MinerMissedDraws.Get(ctx, primary)
			require.NoError(t, err)
			require.Equal(t, uint64(1), missed)
		})
	}
}
