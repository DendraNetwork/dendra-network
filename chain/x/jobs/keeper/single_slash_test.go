package keeper_test

import (
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func TestSingleSlashAuthorityAccounting(t *testing.T) {
	for _, divergence := range []bool{false, true} {
		t.Run(map[bool]string{false: "manual", true: "divergence"}[divergence], func(t *testing.T) {
			f := initFixture(t)
			p := keeper.RedundantTestParams()
			p.SlashLeakBps = 3333
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			require.NoError(t, f.keeper.Miner.Set(f.ctx, "m", types.Miner{MinerId: "m", Stake: 100007}))
			require.NoError(t, f.keeper.Job.Set(f.ctx, "j", types.Job{JobId: "j", MinerId: "m"}))
			require.NoError(t, f.keeper.Pools.Set(f.ctx, types.Pools{Treasury: 7, Validators: 11}))
			f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(100007)))
			srv := keeper.NewMsgServerImpl(f.keeper)
			var err error
			if divergence {
				_, err = srv.ReportDivergence(f.ctx, &types.MsgReportDivergence{
					Creator: f.authority, JobId: "j", MinerCommit: "bad", CorrectCommit: "good",
				})
			} else {
				_, err = srv.SlashMiner(f.ctx, &types.MsgSlashMiner{Creator: f.authority, MinerId: "m"})
			}
			require.NoError(t, err)
			m, err := f.keeper.Miner.Get(f.ctx, "m")
			require.NoError(t, err)
			require.Equal(t, uint64(66675), m.Stake)
			pools, err := f.keeper.Pools.Get(f.ctx)
			require.NoError(t, err)
			require.Equal(t, types.Pools{Treasury: 33339, Validators: 11}, pools)
			require.Equal(t, "100007udndr", f.bank.mod[types.ModuleName].String())
			require.Empty(t, f.bank.burned)
		})
	}
}

func TestSingleSlashClawbackSequence(t *testing.T) {
	f := initFixture(t)
	aeFundModule(f)
	client := sdk.AccAddress([]byte("single-slash-client_"))
	address, err := f.addressCodec.BytesToString(client)
	require.NoError(t, err)
	f.bank.setBalance(client, sdk.NewCoins())
	require.NoError(t, f.keeper.Miner.Set(f.ctx, "m", types.Miner{MinerId: "m", Stake: 1007}))
	job := types.Job{JobId: "j", MinerId: "m", Client: address, Fee: 101}
	p := keeper.RedundantTestParams()
	p.SilenceSlashBps = 3333
	require.NoError(t, f.keeper.ClawbackPaymentForCoverage(f.ctx, &job, p, true))
	m, err := f.keeper.Miner.Get(f.ctx, "m")
	require.NoError(t, err)
	require.Equal(t, uint64(605), m.Stake)
	require.Equal(t, []types.SlashRecord{{MinerId: "m", Amount: 101}, {MinerId: "m", Amount: 301}}, job.SlashRecords)
	require.Equal(t, "101udndr", f.bank.balOf(client).String())
	pools, err := f.keeper.Pools.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(301), pools.Treasury)
	events := sdk.UnwrapSDKContext(f.ctx).EventManager().Events()
	var reasons []string
	for _, event := range events {
		if event.Type == "audit_clawback" {
			for _, attr := range event.Attributes {
				if attr.Key == "reason" {
					reasons = append(reasons, attr.Value)
				}
			}
		}
	}
	require.Equal(t, []string{"no_quorum", "silence_slash"}, reasons)
}
