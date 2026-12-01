package keeper_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"testing"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/emission/module"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// The bank debits every payment, so an assertion cannot pass against a static balance. out counts
// every coin that left the module, so a transfer the counters do not record shows up.
type accountingBank struct {
	balance uint64
	supply  uint64
	out     uint64
}

func (b *accountingBank) SpendableCoins(context.Context, sdk.AccAddress) sdk.Coins {
	return sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(b.balance)))
}

func (b *accountingBank) GetSupply(context.Context, string) sdk.Coin {
	return sdk.NewCoin("udndr", math.NewIntFromUint64(b.supply))
}

func (b *accountingBank) debit(coins sdk.Coins) error {
	n := coins.AmountOf("udndr").Uint64()
	if n > b.balance {
		return fmt.Errorf("unfunded transfer %d > %d", n, b.balance)
	}
	b.balance -= n
	b.out += n
	return nil
}

func (b *accountingBank) SendCoinsFromModuleToModule(_ context.Context, _, _ string, coins sdk.Coins) error {
	return b.debit(coins)
}

func (b *accountingBank) SendCoinsFromModuleToAccount(_ context.Context, _ string, _ sdk.AccAddress, coins sdk.Coins) error {
	return b.debit(coins)
}

func accountingFixture(t *testing.T, balance uint64) (keeper.Keeper, sdk.Context, *accountingBank) {
	t.Helper()
	enc := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("accounting")).Ctx
	b := &accountingBank{balance: balance, supply: 10_000_000_000_000}
	address := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())
	k := keeper.NewKeeper(runtime.NewKVStoreService(key), enc.Codec, address, authtypes.NewModuleAddress(types.GovModuleName), b)
	return k, ctx, b
}

// emissionCounter reads one counter of the identity. A counter never written is worth zero, the rule of
// x/emission/keeper/epoch.go::poolValue; any other read error is red.
func emissionCounter(t *testing.T, ctx context.Context, item collections.Item[uint64]) uint64 {
	t.Helper()
	n, err := item.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return 0
	}
	require.NoError(t, err)
	return n
}

// emissionLiabilities is what the module account must hold: Reserve + WorkPool + AvailPool + JudgeFees,
// the sum x/emission/keeper/epoch.go::RunEpoch, presence.go::runPresenceEpoch and
// genesis.go::reserveIsBacked require, in a width that cannot wrap.
func emissionLiabilities(t *testing.T, ctx context.Context, k keeper.Keeper) math.Int {
	t.Helper()
	total := math.ZeroInt()
	for _, item := range []collections.Item[uint64]{k.Reserve, k.WorkPool, k.AvailPool, k.JudgeFees} {
		total = total.Add(math.NewIntFromUint64(emissionCounter(t, ctx, item)))
	}
	return total
}

// assertEmissionAccounting is the identity with equality: balance == Reserve + WorkPool + AvailPool +
// JudgeFees (x/emission/keeper/epoch.go::RunEpoch, pay_work.go::PayWork, judge_pay.go::AddJudgeFees).
func assertEmissionAccounting(t *testing.T, ctx context.Context, k keeper.Keeper, balance uint64) {
	t.Helper()
	assertEmissionSurplus(t, ctx, k, balance, 0)
}

// assertEmissionSurplus is the same identity for an account that also holds surplus, coins no counter
// promises: the reserve split model leaves them where they are, and the presence model sweeps them into the
// Reserve at its next epoch (presence.go::runPresenceEpoch).
func assertEmissionSurplus(t *testing.T, ctx context.Context, k keeper.Keeper, balance, surplus uint64) {
	t.Helper()
	require.Equal(t, emissionLiabilities(t, ctx, k).Add(math.NewIntFromUint64(surplus)).String(), math.NewIntFromUint64(balance).String(),
		"emission balance must equal Reserve + WorkPool + AvailPool + JudgeFees, plus the surplus no counter promises")
}

// TestChainChecksEmissionInvariant keeps the identity of x/emission/keeper/epoch.go::RunEpoch through every
// transition of the reserve split model with each counter of it funded: the two pools paid out
// (pay_work.go::PayWork, pay_avail.go::PayAvail), judges' fees received (judge_pay.go::AddJudgeFees), an epoch
// exactly backed, and an epoch over coins no counter promises, which must stay in the account untouched.
func TestChainChecksEmissionInvariant(t *testing.T) {
	k, ctx, bank := accountingFixture(t, 10500)
	gen := types.DefaultGenesis()
	gen.Params.EpochBlocks = 1
	gen.State = &types.EmissionState{Reserve: 9000, WorkPool: 700, AvailPool: 300, JudgeFees: 500, LastSupply: bank.supply}
	require.NoError(t, k.InitGenesis(ctx, *gen))
	assertEmissionAccounting(t, ctx, k, bank.balance)
	_, err := k.PayWork(ctx, sdk.AccAddress(make([]byte, 20)), 100)
	require.NoError(t, err)
	assertEmissionAccounting(t, ctx, k, bank.balance)
	_, err = k.PayAvail(ctx, sdk.AccAddress(make([]byte, 20)), 100)
	require.NoError(t, err)
	assertEmissionAccounting(t, ctx, k, bank.balance)
	// x/jobs sends the judges' share of a job and has it counted in one step.
	bank.balance += 250
	require.NoError(t, k.AddJudgeFees(ctx, 250))
	assertEmissionAccounting(t, ctx, k, bank.balance)

	require.NoError(t, k.RunEpoch(ctx.WithBlockHeight(1)))
	assertEmissionAccounting(t, ctx, k, bank.balance)
	security := emissionCounter(t, ctx, k.SecurityDistributedTotal)
	require.Positive(t, security, "the epoch must transfer a security tranche")

	const surplus = 1234
	bank.balance += surplus // coins sent to the module account that no counter promises
	require.NoError(t, k.RunEpoch(ctx.WithBlockHeight(2)))
	assertEmissionSurplus(t, ctx, k, bank.balance, surplus)
	require.Greater(t, emissionCounter(t, ctx, k.SecurityDistributedTotal), security, "the second epoch must transfer too")
	require.Equal(t, uint64(750), emissionCounter(t, ctx, k.JudgeFees), "the reserve split model never pays the judges' fees")
	require.Equal(t, emissionCounter(t, ctx, k.SecurityDistributedTotal)+emissionCounter(t, ctx, k.WorkPaidTotal)+emissionCounter(t, ctx, k.AvailPaidTotal), bank.out,
		"every coin that left the module is a counted payment")
}

// FuzzRunEpochBacking holds x/emission/keeper/epoch.go::RunEpoch to its backing rule over every counter it
// sums (Reserve, WorkPool, AvailPool, JudgeFees). Below their sum the epoch defers and nothing moves
// (epoch.go::deferEpoch). At or above it, the security tranche is the only coin that leaves, once, as
// SecurityDistributedTotal records it, and the surplus the account held beyond its counters is still there.
func FuzzRunEpochBacking(f *testing.F) {
	// reserve, work, avail, judges, balance, security bps
	f.Add(uint64(10000), uint64(0), uint64(0), uint64(0), uint64(7000), uint64(1))
	f.Add(uint64(10000), uint64(0), uint64(0), uint64(0), uint64(10000), uint64(1))
	f.Add(uint64(10000), uint64(0), uint64(0), uint64(0), uint64(0), uint64(0))
	f.Add(uint64(9000), uint64(700), uint64(300), uint64(500), uint64(10500), uint64(3000)) // backed exactly
	f.Add(uint64(9000), uint64(700), uint64(300), uint64(500), uint64(10499), uint64(3000)) // one judge coin short
	f.Add(uint64(9000), uint64(700), uint64(300), uint64(500), uint64(10000), uint64(3000)) // the judges' fees unbacked
	f.Add(uint64(9000), uint64(700), uint64(300), uint64(500), uint64(23456), uint64(3000)) // a surplus
	f.Add(uint64(9000), uint64(700), uint64(300), uint64(500), uint64(10501), uint64(10000))
	f.Fuzz(func(t *testing.T, reserve, work, avail, judges, balance, security uint64) {
		reserve %= 1_000_000
		work %= 1_000_000
		avail %= 1_000_000
		judges %= 1_000_000
		balance %= 5_000_000 // on both sides of the counters' sum, which stays below 4_000_000
		k, ctx, bank := accountingFixture(t, balance)
		p := types.DefaultParams()
		p.EpochBlocks = 1
		p.ReserveReleaseBps = 10000
		p.WorkSplitBps = 0
		p.AvailSplitBps = 10000 - security%10001
		require.NoError(t, p.Validate())
		require.NoError(t, k.Params.Set(ctx, p))
		require.NoError(t, k.Reserve.Set(ctx, reserve))
		require.NoError(t, k.WorkPool.Set(ctx, work))
		require.NoError(t, k.AvailPool.Set(ctx, avail))
		require.NoError(t, k.JudgeFees.Set(ctx, judges))
		require.NoError(t, k.LastSupply.Set(ctx, bank.supply))
		required := reserve + work + avail + judges
		require.NoError(t, k.RunEpoch(ctx.WithBlockHeight(1)))
		sent := emissionCounter(t, ctx, k.SecurityDistributedTotal)
		if balance < required {
			// x/emission/keeper/epoch.go::deferEpoch must preserve every liability.
			require.Equal(t, reserve, emissionCounter(t, ctx, k.Reserve), "an underfunded epoch must defer before any transfer")
			require.Equal(t, work, emissionCounter(t, ctx, k.WorkPool))
			require.Equal(t, avail, emissionCounter(t, ctx, k.AvailPool))
			require.Equal(t, judges, emissionCounter(t, ctx, k.JudgeFees))
			require.Zero(t, sent)
			require.Equal(t, balance, bank.balance)
			require.Zero(t, bank.out)
			return
		}
		require.Equal(t, sent, bank.out, "the security tranche is the only coin that leaves, and it leaves once")
		require.Equal(t, judges, emissionCounter(t, ctx, k.JudgeFees), "the reserve split model never pays the judges' fees")
		assertEmissionSurplus(t, ctx, k, bank.balance, balance-required)
	})
}

// TestChainChecksEmissionSimulation exercises the release of x/emission/keeper/epoch.go::RunEpoch, both
// payout paths (pay_work.go::PayWork, pay_avail.go::PayAvail) and the judges' fees x/jobs sends
// (judge_pay.go::AddJudgeFees), over an account that holds every counter and coins none of them promises,
// with the identity after every transition. The application simulation adds block-hook coverage.
func TestChainChecksEmissionSimulation(t *testing.T) {
	for _, seed := range []int64{1, 42, 4242} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			const blocks = 40
			const surplus = 54321 // the reserve split model has no sweep: these coins stay where they are
			r := rand.New(rand.NewSource(seed))
			reserve, work, avail, judges := uint64(1_000_000_000), uint64(700_000), uint64(300_000), uint64(r.Intn(500_000)+1)
			k, ctx, bank := accountingFixture(t, reserve+work+avail+judges+surplus)
			gen := types.DefaultGenesis()
			gen.Params.EpochBlocks = 2
			gen.State = &types.EmissionState{Reserve: reserve, WorkPool: work, AvailPool: avail, JudgeFees: judges, LastSupply: bank.supply}
			require.NoError(t, k.InitGenesis(ctx, *gen))
			assertEmissionSurplus(t, ctx, k, bank.balance, surplus)
			for height := int64(1); height <= blocks; height++ {
				ctx = ctx.WithBlockHeight(height)
				bank.supply -= uint64(r.Intn(10000))
				require.NoError(t, k.RunEpoch(ctx))
				assertEmissionSurplus(t, ctx, k, bank.balance, surplus)
				_, err := k.PayWork(ctx, sdk.AccAddress(make([]byte, 20)), uint64(r.Intn(10000)))
				require.NoError(t, err)
				assertEmissionSurplus(t, ctx, k, bank.balance, surplus)
				_, err = k.PayAvail(ctx, sdk.AccAddress(make([]byte, 20)), uint64(r.Intn(10000)))
				require.NoError(t, err)
				assertEmissionSurplus(t, ctx, k, bank.balance, surplus)
				if r.Intn(3) == 0 {
					fee := uint64(r.Intn(5000) + 1)
					bank.balance += fee
					require.NoError(t, k.AddJudgeFees(ctx, fee))
					judges += fee
					assertEmissionSurplus(t, ctx, k, bank.balance, surplus)
				}
				require.Equal(t, judges, emissionCounter(t, ctx, k.JudgeFees), "the reserve split model never pays the judges' fees")
			}
			security := emissionCounter(t, ctx, k.SecurityDistributedTotal)
			require.Positive(t, security, "the simulation must transfer real emission coins")
			require.Equal(t, security+emissionCounter(t, ctx, k.WorkPaidTotal)+emissionCounter(t, ctx, k.AvailPaidTotal), bank.out,
				"every coin that left the module is a counted payment")
			t.Logf("seed=%d blocks=%d security=%d judge_fees=%d surplus=%d", seed, blocks, security, judges, surplus)
		})
	}
}
