package keeper_test

import (
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Benches of the GPU presence source (presence_source.go): the own stake that counts is the
// low-water mark over the window, an addition does not raise it, and a miner registered in the
// window earns nothing for it.

func presenceOf(t *testing.T, f *fixture, from, to uint64) map[string]uint64 {
	t.Helper()
	got, err := keeper.NewPresenceSource(f.keeper).GPUPresence(f.ctx, from, to)
	require.NoError(t, err)
	out := map[string]uint64{}
	for _, g := range got {
		out[g.Address.String()] = g.OwnStake
	}
	return out
}

func TestPresenceSourceLowWaterMark(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	at(f, 1, 1_000_000)
	p, _ := f.keeper.Params.Get(f.ctx)
	low, lowAddr := stakeMiner(t, f, 1, 5000)
	up, upAddr := stakeMiner(t, f, 40, 5000)
	for _, m := range []types.Miner{low, up} {
		// Every miner opens a window at height 1 and works in it.
		require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: 1, Low: m.Stake}))
		require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 50))
	}
	at(f, 40, 1_000_100)
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: low.Creator, MinerId: low.MinerId, Amount: 3000})
	require.NoError(t, err)
	at(f, 45, 1_000_200)
	_, err = srv.AddStake(f.ctx, &types.MsgAddStake{Creator: low.Creator, MinerId: low.MinerId, Amount: 9000})
	require.NoError(t, err)
	_, err = srv.AddStake(f.ctx, &types.MsgAddStake{Creator: up.Creator, MinerId: up.MinerId, Amount: 9000})
	require.NoError(t, err)
	// Registered in the middle of the window: nothing for it.
	at(f, 60, 1_000_300)
	late, raw := lateMiner(t, f, srv, 80, p.MinStake)
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, late, 70))
	// Even with a positive mark, a mark opened after the window's start pays nothing for it.
	require.NoError(t, f.keeper.StakeLow.Set(f.ctx, late, types.StakeLow{SinceHeight: 60, Low: p.MinStake}))

	at(f, 100, 1_000_400)
	got := presenceOf(t, f, 1, 100)
	require.Equal(t, uint64(2000), got[lowAddr.String()], "a withdrawal in the window pays on what was left")
	require.Equal(t, uint64(5000), got[upAddr.String()], "an addition does not raise the mark")
	_, ok := got[raw.String()]
	require.False(t, ok, "registered in the window")

	// The next window starts on the stake held now.
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, low.MinerId, 150))
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, up.MinerId, 150))
	at(f, 200, 1_000_500)
	got = presenceOf(t, f, 100, 200)
	require.Equal(t, uint64(11000), got[lowAddr.String()])
	require.Equal(t, uint64(14000), got[upAddr.String()])
}

// No work in the window, no presence. The window's work runs from the block fromHeight on (the call is made
// in the BeginBlock of x/emission, before the block's transactions): a commit of the block before it belongs
// to the previous window.
func TestPresenceSourceRequiresWork(t *testing.T) {
	f := initFixture(t)
	at(f, 1, 1_000_000)
	m, addr := stakeMiner(t, f, 1, 5000)
	require.NoError(t, f.keeper.StakeLow.Set(f.ctx, m.MinerId, types.StakeLow{SinceHeight: 2, Low: 5000}))
	require.NoError(t, f.keeper.MinerLastCommitHeight.Set(f.ctx, m.MinerId, 1))
	at(f, 100, 1_000_100)
	_, ok := presenceOf(t, f, 2, 100)[addr.String()]
	require.False(t, ok)
}

// The payee is the miner's payout address, or its operator.
func TestPresenceSourcePayee(t *testing.T) {
	f := initFixture(t)
	m, addr := stakeMiner(t, f, 1, 5000)
	payout, _ := f.addressCodec.BytesToString([]byte("payout-of-the-miner_"))
	m.PayoutAddress = payout
	require.NoError(t, f.keeper.Miner.Set(f.ctx, m.MinerId, m))
	got, err := keeper.NewPresenceSource(f.keeper).PayeeOf(f.ctx, addr)
	require.NoError(t, err)
	require.Equal(t, payout, got.String())
	_, err = keeper.NewPresenceSource(f.keeper).PayeeOf(f.ctx, sdk.AccAddress([]byte("nobody-registered-it")))
	require.Error(t, err)
}

// lateMiner registers a miner through CreateMiner, which opens its mark at the current height.
func lateMiner(t *testing.T, f *fixture, srv types.MsgServer, seed byte, stake uint64) (string, sdk.AccAddress) {
	t.Helper()
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	addr, err := f.addressCodec.BytesToString(raw)
	require.NoError(t, err)
	id, err := types.DeriveMinerID(raw)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(raw), richCoins())
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{EncPubkey: testEncPubkey, Creator: addr, MinerId: id, Stake: stake})
	require.NoError(t, err)
	return id, sdk.AccAddress(raw)
}
