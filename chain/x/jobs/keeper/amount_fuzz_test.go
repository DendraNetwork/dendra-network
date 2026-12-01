package keeper_test

import (
	"math/bits"
	"strings"
	"testing"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func FuzzMessageAmounts(f *testing.F) {
	for operation := uint8(0); operation < 5; operation++ {
		for _, n := range []uint64{0, 1, 999, 1000, 1001, 10_000_000_000_000, 999_999_999_999_999, 1_000_000_000_000_000, 1_000_000_000_000_001, ^uint64(0)} {
			f.Add(operation, n)
		}
	}
	f.Fuzz(func(t *testing.T, operation uint8, amount uint64) {
		fixture := initFixture(t)
		srv := keeper.NewMsgServerImpl(fixture.keeper)
		raw := make([]byte, 20)
		creator, err := fixture.addressCodec.BytesToString(raw)
		require.NoError(t, err)
		const supply = uint64(10_000_000_000_000)
		fixture.bank.setBalance(sdk.AccAddress(raw), sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(supply))))
		switch operation % 5 {
		case 0:
			id := deriveIDFor(t, fixture, creator)
			_, err = srv.CreateMiner(fixture.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: creator, MinerId: id, Stake: amount})
			if err != nil {
				return
			}
			miner, err := fixture.keeper.Miner.Get(fixture.ctx, id)
			require.NoError(t, err)
			// msg_server_miner.go::CreateMiner backs the stake with a real deposit.
			require.Equal(t, amount, miner.Stake)
			require.Equal(t, amount, fixture.bank.mod[types.ModuleName].AmountOf("udndr").Uint64())
			if hi, _ := bits.Mul64(miner.Stake, keeper.RedundantTestParams().SlashLeakBps); hi != 0 {
				t.Fatal("accepted overflowing slash operand")
			}
		case 1:
			seedJurorPool(t, fixture, 5)
			_, err = srv.OpenJob(fixture.ctx, &types.MsgOpenJob{Creator: creator, JobId: "amount-job", Fee: amount})
			if err != nil {
				return
			}
			// msg_server_open_job.go::OpenJob holds the fee; settlement multiplies
			// it by the validated protocol and burn rates before division.
			for _, rate := range []uint64{keeper.RedundantTestParams().ProtocolFeeBps, keeper.RedundantTestParams().FeeBurnBps} {
				if hi, _ := bits.Mul64(amount, rate); hi != 0 {
					t.Fatal("accepted overflowing fee operand")
				}
			}
			require.Equal(t, amount, fixture.bank.mod[types.ModuleName].AmountOf("udndr").Uint64())
		case 2:
			_, err = srv.PayReal(fixture.ctx, &types.MsgPayReal{Creator: creator, Recipient: creator, Amount: amount})
			if err != nil {
				return
			}
			// msg_server_pay_real.go::PayReal uses math.Int and bank conservation.
			require.Equal(t, supply, fixture.bank.balOf(sdk.AccAddress(raw)).AmountOf("udndr").Uint64())
		case 3:
			require.NoError(t, fixture.keeper.Miner.Set(fixture.ctx, "training", types.Miner{MinerId: "training"}))
			// msg_server_reward_training.go::RewardTraining is dormant (G98): every amount is refused, even
			// from the authority, and the training pool is never credited.
			_, err = srv.RewardTraining(fixture.ctx, &types.MsgRewardTraining{Creator: fixture.authority, MinerId: "training", Units: amount})
			if err == nil {
				t.Fatalf("dormant reward-training accepted units=%d", amount)
			}
			if pool, pErr := fixture.keeper.Pools.Get(fixture.ctx); pErr == nil {
				require.Zero(t, pool.TrainingPaid)
			}
		case 4:
			ids := []string{"first", "second", "third"}
			for i, id := range ids {
				recipientBytes := make([]byte, 20)
				recipientBytes[0] = byte(i + 1)
				recipient, err := fixture.addressCodec.BytesToString(recipientBytes)
				require.NoError(t, err)
				fixture.bank.setBalance(sdk.AccAddress(recipientBytes), sdk.Coins{})
				require.NoError(t, fixture.keeper.Miner.Set(fixture.ctx, id, types.Miner{MinerId: id, Operator: recipient}))
				require.NoError(t, fixture.keeper.Commit.Set(fixture.ctx, "amount-job__"+id, types.Commit{JobId: "amount-job", ResultCommit: "same"}))
			}
			require.NoError(t, fixture.keeper.Job.Set(fixture.ctx, "amount-job", types.Job{JobId: "amount-job", Client: creator, State: "open"}))
			require.NoError(t, fixture.keeper.WorkCommittee.Set(fixture.ctx, "amount-job", strings.Join(ids, ",")))
			_, err = srv.SettlePay(fixture.ctx, &types.MsgSettlePay{Creator: creator, JobId: "amount-job", Amount: amount})
			if err != nil {
				return
			}
			// msg_server_settle_pay.go::SettlePay divides among three winners and
			// assigns the remainder; the sender must lose exactly Amount.
			require.Equal(t, supply-amount, fixture.bank.balOf(sdk.AccAddress(raw)).AmountOf("udndr").Uint64())
		}
	})
}
