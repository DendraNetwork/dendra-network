package keeper_test

import (
	"math"
	"strconv"
	"testing"

	coinmath "cosmossdk.io/math"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

func TestRunEpochBacksAllCountersBeforeSecurityTransfer(t *testing.T) {
	const reserve, work, avail uint64 = 100000, 7000, 11000
	const required = reserve + work + avail
	for _, security := range []bool{true, false} {
		name := "positive_security"
		workSplit := uint64(5000)
		if !security {
			name, workSplit = "zero_security", 8000
		}
		for _, tc := range []struct {
			name    string
			balance uint64
		}{
			{"empty", 0},
			{"tranche_only", 6600},
			{"reserve_only", reserve},
			{"one_short", required - 1},
			{"exact", required},
			{"surplus", required + 1},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				f := initFixture(t)
				p := types.NewParams(2200, workSplit, 2000, 15000, 20)
				require.NoError(t, p.Validate())
				require.NoError(t, f.keeper.Params.Set(f.ctx, p))
				require.NoError(t, f.keeper.Reserve.Set(f.ctx, reserve))
				require.NoError(t, f.keeper.WorkPool.Set(f.ctx, work))
				require.NoError(t, f.keeper.AvailPool.Set(f.ctx, avail))
				require.NoError(t, f.keeper.SecurityDistributedTotal.Set(f.ctx, 90))
				require.NoError(t, f.keeper.LastEpoch.Set(f.ctx, 0))
				require.NoError(t, f.keeper.LastSupply.Set(f.ctx, 1000000))
				f.bank.supply, f.bank.spendable = 990000, tc.balance
				r := keeper.EpochRelease(reserve, 10000, keeper.Params{
					ReserveReleaseBps: p.ReserveReleaseBps, WorkSplitBps: p.WorkSplitBps,
					AvailSplitBps: p.AvailSplitBps, WorkGateBps: p.WorkGateBps,
				})
				require.Equal(t, security, r.Security > 0)
				ctx := epochCtx(f, 100)
				require.NoError(t, f.keeper.RunEpoch(ctx))
				gotReserve, err := f.keeper.Reserve.Get(ctx)
				require.NoError(t, err)
				gotWork, err := f.keeper.WorkPool.Get(ctx)
				require.NoError(t, err)
				gotAvail, err := f.keeper.AvailPool.Get(ctx)
				require.NoError(t, err)
				gotSecurity, err := f.keeper.SecurityDistributedTotal.Get(ctx)
				require.NoError(t, err)
				last, err := f.keeper.LastEpoch.Get(ctx)
				require.NoError(t, err)
				require.Equal(t, uint64(100), last)
				supply, err := f.keeper.LastSupply.Get(ctx)
				require.NoError(t, err)
				if tc.balance < required {
					require.Equal(t, reserve, gotReserve)
					require.Equal(t, work, gotWork)
					require.Equal(t, avail, gotAvail)
					require.Equal(t, uint64(90), gotSecurity)
					require.Equal(t, uint64(1000000), supply)
					require.Empty(t, f.bank.moved, "the backing check must precede the transfer")
					require.Equal(t, "module_account_cannot_back_accounting", eventAttrs(t, ctx, "emission_epoch_deferred")["reason"])
					requireNoEvent(t, ctx, "emission_epoch")
				} else {
					require.Equal(t, r.NewReserve, gotReserve)
					require.Equal(t, work+r.Work, gotWork)
					require.Equal(t, avail+r.Avail, gotAvail)
					require.Equal(t, 90+r.Security, gotSecurity)
					require.Equal(t, f.bank.supply, supply)
					require.Equal(t, coinmath.NewIntFromUint64(r.Security), f.bank.moved[authtypes.FeeCollectorName].AmountOf("udndr"))
					require.Equal(t, required-r.Security, gotReserve+gotWork+gotAvail)
					requireNoEvent(t, ctx, "emission_epoch_deferred")
					eventAttrs(t, ctx, "emission_epoch")
				}
			})
		}
	}
}

func TestRunEpochBackingSumDoesNotWrap(t *testing.T) {
	f := initFixture(t)
	require.NoError(t, f.keeper.Params.Set(f.ctx, types.NewParams(2200, 5000, 2000, 15000, 20)))
	require.NoError(t, f.keeper.Reserve.Set(f.ctx, 100000))
	require.NoError(t, f.keeper.WorkPool.Set(f.ctx, math.MaxUint64-50000))
	require.NoError(t, f.keeper.AvailPool.Set(f.ctx, math.MaxUint64-10000))
	f.bank.supply, f.bank.spendable = 1000000, math.MaxUint64
	ctx := epochCtx(f, 100)
	require.NoError(t, f.keeper.RunEpoch(ctx))
	require.Empty(t, f.bank.moved)
	require.Equal(t, "module_account_cannot_back_accounting", eventAttrs(t, ctx, "emission_epoch_deferred")["reason"])
}

func TestRunEpochDefersUnreadablePoolBeforeSecurityTransfer(t *testing.T) {
	for _, pool := range []string{"work", "availability"} {
		t.Run(pool, func(t *testing.T) {
			f := initFixture(t)
			const reserve, work, avail uint64 = 100000, 7000, 11000
			p := types.NewParams(2200, 5000, 2000, 15000, 20)
			require.NoError(t, p.Validate())
			require.NoError(t, f.keeper.Params.Set(f.ctx, p))
			require.NoError(t, f.keeper.Reserve.Set(f.ctx, reserve))
			require.NoError(t, f.keeper.WorkPool.Set(f.ctx, work))
			require.NoError(t, f.keeper.AvailPool.Set(f.ctx, avail))
			require.NoError(t, f.keeper.SecurityDistributedTotal.Set(f.ctx, 90))
			require.NoError(t, f.keeper.WorkPaidTotal.Set(f.ctx, 3))
			require.NoError(t, f.keeper.AvailPaidTotal.Set(f.ctx, 4))
			require.NoError(t, f.keeper.LastEpoch.Set(f.ctx, 0))
			require.NoError(t, f.keeper.LastSupply.Set(f.ctx, 1000000))
			f.bank.supply, f.bank.spendable = 990000, reserve+work+avail
			release := keeper.EpochRelease(reserve, 10000, keeper.Params{
				ReserveReleaseBps: p.ReserveReleaseBps, WorkSplitBps: p.WorkSplitBps,
				AvailSplitBps: p.AvailSplitBps, WorkGateBps: p.WorkGateBps,
			})
			require.Positive(t, release.Security, "the test must exercise the transfer branch")
			ctx := epochCtx(f, 100)
			store := ctx.KVStore(f.storeKey)
			key, item := types.WorkPoolKey, f.keeper.WorkPool
			if pool == "availability" {
				key, item = types.AvailPoolKey, f.keeper.AvailPool
			}
			// Invalid encoding exercises the real read failure rather than an absent counter.
			store.Set(key.Bytes(), []byte{1})
			_, err := item.Get(ctx)
			require.Error(t, err)
			keys := [][]byte{
				types.ReserveKey.Bytes(), types.WorkPoolKey.Bytes(), types.AvailPoolKey.Bytes(),
				types.SecurityDistributedTotalKey.Bytes(), types.LastSupplyKey.Bytes(),
				types.WorkPaidTotalKey.Bytes(), types.AvailPaidTotalKey.Bytes(),
			}
			before := make([][]byte, len(keys))
			for i, counterKey := range keys {
				before[i] = append([]byte(nil), store.Get(counterKey)...)
			}

			require.NoError(t, f.keeper.RunEpoch(ctx))
			require.Empty(t, f.bank.moved, "unreadable accounting must stop the security transfer")
			require.Empty(t, f.bank.paid)
			attrs := eventAttrs(t, ctx, "emission_epoch_deferred")
			require.Equal(t, "pool_counter_unreadable", attrs["reason"])
			require.Equal(t, strconv.FormatUint(release.Security, 10), attrs["expected_security"])
			requireNoEvent(t, ctx, "emission_epoch")
			for i, counterKey := range keys {
				require.Equal(t, before[i], store.Get(counterKey), "counter %q changed", counterKey)
			}
			last, err := f.keeper.LastEpoch.Get(ctx)
			require.NoError(t, err)
			require.Equal(t, uint64(100), last, "only the deferred epoch height advances")
		})
	}
}
