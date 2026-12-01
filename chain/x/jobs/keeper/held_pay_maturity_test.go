package keeper_test

import (
	"testing"

	"github.com/cosmos/cosmos-sdk/types/bech32"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The end of a held entry (G120): stake_queue.go::matureUnbonding pays it once held_pay_seconds have passed
// and no open obligation of its miner remains, into the stake while open_phase.held_pay_to_stake is set and
// the miner is still registered, else to the payee it was held for.

// hpPaidJob pays one job of fee 10 001 through Payout to "ma" (no stake), "mb" (no stake) and "mc" (at
// min_stake), at height hpHeight on day 1, and returns the payees and the part held from each of the first two.
func hpPaidJob(t *testing.T, f *fixture) (pa, pb, pc string, held uint64) {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	pa, pb, pc = hpMiner(t, f, "ma", 0), hpMiner(t, f, "mb", 0), hpMiner(t, f, "mc", 30*dndr)
	const fee = uint64(10_001)
	hpJob(t, f, "jP", fee, hpSame("ma", "mb", "mc"))
	_, err = keeper.NewMsgServerImpl(f.keeper).Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "jP"})
	require.NoError(t, err)
	held = hpHalf((fee - fee*p.FeeBurnBps/10000) / 3)
	q, _ := hpQueue(t, f, "ma")
	require.Equal(t, held, q, "the bench needs a held entry to mature")
	return pa, pb, pc, held
}

func hpStake(t *testing.T, f *fixture, id string) uint64 {
	t.Helper()
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	return m.Stake
}

// held_pay_to_stake: at the completion second, not before, the held part becomes stake; the coins do not
// leave the module.
func TestHeldPayMaturesIntoTheStake(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	pa, _, _, held := hpPaidJob(t, f)
	paidBefore, module := ssBal(t, f, pa), moduleUdndr(f)
	done := hpGenesis + hpDay + hpHold

	at(f, hpHeight+1, done-1)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Zero(t, hpStake(t, f, "ma"))
	q, _ := hpQueue(t, f, "ma")
	require.Equal(t, held, q, "not before the completion second")

	at(f, hpHeight+2, done)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, held, hpStake(t, f, "ma"), "the held part is added to the stake")
	require.Equal(t, held, hpStake(t, f, "mb"))
	q, _ = hpQueue(t, f, "ma")
	require.Zero(t, q)
	require.Equal(t, paidBefore, ssBal(t, f, pa), "nothing more to the payee")
	require.Equal(t, module, moduleUdndr(f), "the coins stay in the module, as stake now")
	hpBacked(t, f)
}

// held_pay_to_stake off: the payee is paid the held part.
func TestHeldPayMaturesToThePayee(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	hpSet(t, f, func(p *types.Params) { p.OpenPhase.HeldPayToStake = false })
	pa, _, _, held := hpPaidJob(t, f)
	paidBefore, module := ssBal(t, f, pa), moduleUdndr(f)
	at(f, hpHeight+1, hpGenesis+hpDay+hpHold)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, paidBefore+held, ssBal(t, f, pa))
	require.Zero(t, hpStake(t, f, "ma"), "not added to the stake")
	q, _ := hpQueue(t, f, "ma")
	require.Zero(t, q)
	require.Equal(t, module-2*held, moduleUdndr(f), "both held parts left the module")
	hpBacked(t, f)
}

// A miner that left the registry: the payee is paid, whatever held_pay_to_stake says.
func TestHeldPayOfAMinerThatLeftGoesToThePayee(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	pa, _, _, held := hpPaidJob(t, f)
	require.NoError(t, f.keeper.Miner.Remove(f.ctx, "ma"))
	paidBefore := ssBal(t, f, pa)
	at(f, hpHeight+1, hpGenesis+hpDay+hpHold)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, paidBefore+held, ssBal(t, f, pa))
	q, _ := hpQueue(t, f, "ma")
	require.Zero(t, q)
	require.Equal(t, held, hpStake(t, f, "mb"), "a miner still registered gets its stake")
}

// A held entry waits for every open obligation of its miner, even one on a job frozen after the entry: a
// cheating sanction takes held pay whatever its height. A withdrawal waits only for the obligations that can
// reach it (frozen at or below its height). Once the obligation is gone, the held entry matures at its retry.
func TestHeldPayWaitsForEveryObligation(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	_, _, _, held := hpPaidJob(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	mc, err := f.keeper.Miner.Get(f.ctx, "mc")
	require.NoError(t, err)
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: mc.Creator, MinerId: "mc", Amount: dndr})
	require.NoError(t, err)
	// Each of them holds the fee of a later paid optimistic job, frozen above both entries.
	for _, id := range []string{"ma", "mc"} {
		job := "jL-" + id
		require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, job, 50))
		require.NoError(t, f.keeper.Job.Set(f.ctx, job, types.Job{JobId: job, MinerId: id, State: "open+paid+optimistic", Fee: 2}))
		require.NoError(t, f.keeper.HeldFee.Set(f.ctx, job, 1))
		hpFund(f, 1)
	}
	p, _ := f.keeper.Params.Get(f.ctx)
	done := hpGenesis + hpDay + hpHold
	require.Equal(t, done, hpGenesis+hpDay+int64(p.Stake.UnbondingSeconds), "both entries fall due together")

	_, ec := hpQueue(t, f, "mc")
	require.Len(t, ec, 1)
	require.False(t, ec[0].Held, "a withdrawal is not held pay")

	at(f, 60, done)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, dndr, ssBal(t, f, mc.Creator), "the withdrawal is paid: the later job cannot reach it")
	q, es := hpQueue(t, f, "ma")
	require.Equal(t, held, q, "the held entry waits")
	require.Len(t, es, 1)
	// done is 1 701 296 000, 2 800 s before a whole hour (472 583 x 3 600 = 1 701 298 800).
	require.Equal(t, done+2800, es[0].CompletionTime, "looked at again at the next whole hour")
	require.Zero(t, hpStake(t, f, "ma"))

	require.NoError(t, f.keeper.HeldFee.Remove(f.ctx, "jL-ma"))
	at(f, 61, done+3600)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, held, hpStake(t, f, "ma"), "matured once the obligation is gone")
}

// Unreadable params: a held entry is kept (rule of zero), and matures once they can be read again.
func TestHeldPayKeptWhileTheParamsCannotBeRead(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	pa, _, _, held := hpPaidJob(t, f)
	paidBefore := ssBal(t, f, pa)
	done := hpGenesis + hpDay + hpHold
	require.NoError(t, f.keeper.Params.Remove(f.ctx))
	at(f, hpHeight+1, done)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	q, _ := hpQueue(t, f, "ma")
	require.Equal(t, held, q, "kept")
	require.Equal(t, paidBefore, ssBal(t, f, pa))
	require.Zero(t, hpStake(t, f, "ma"))

	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	at(f, hpHeight+2, done+3600)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, held, hpStake(t, f, "ma"))
}

// Held entries never count against stake.max_unbonding_entries: a pay never takes a withdrawal away.
func TestHeldPayNeverBlocksAWithdrawal(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	hpMiner(t, f, "wa", 10*dndr)
	hpMiner(t, f, "wb", 0)
	hpMiner(t, f, "wc", 0)
	p, _ := f.keeper.Params.Get(f.ctx)
	limit := p.Stake.MaxUnbondingEntries
	for i := uint64(0); i <= limit; i++ {
		// A slice of the hold apart (held_pay_seconds / 48 = 25 200 s): pays of one slice join one entry.
		at(f, hpHeight, hpGenesis+hpDay+int64(i)*25_200)
		job := "jW" + string(rune('a'+i))
		hpJob(t, f, job, 10_001, hpSame("wa", "wb", "wc"))
		_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: job})
		require.NoError(t, err)
	}
	_, es := hpQueue(t, f, "wa")
	require.Len(t, es, int(limit)+1, "more held entries than the withdrawal limit")
	wa, err := f.keeper.Miner.Get(f.ctx, "wa")
	require.NoError(t, err)
	for i := uint64(0); i < limit; i++ {
		_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: wa.Creator, MinerId: "wa", Amount: 1})
		require.NoError(t, err, "withdrawal %d", i+1)
	}
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: wa.Creator, MinerId: "wa", Amount: 1})
	require.Error(t, err, "the limit still holds for withdrawals")
}

// A held entry survives an export and an import: its recipient is the payout address, not the creator its
// miner id derives from, and the genesis accepts it as the chain wrote it. It then matures into the stake.
func TestHeldPayGenesisRoundTrip(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	var ids []string
	trios := map[string]payeeTrio{}
	for _, seed := range []string{"g1", "g2", "g3"} {
		pt := payeeAccounts(t, f, "hp"+seed)
		id := registerWithPayee(t, f, srv, pt, 0)
		ids = append(ids, id)
		trios[id] = pt
	}
	const fee = uint64(10_001)
	commits := map[string]string{}
	for _, id := range ids {
		commits[id] = "1,2,3"
	}
	hpJob(t, f, "jG", fee, commits)
	_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "jG"})
	require.NoError(t, err)
	held := hpHalf((fee - fee*p.FeeBurnBps/10000) / 3)

	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	require.Len(t, gs.UnbondingQueue, 3)

	g := initFixture(t)
	at(g, 0, hpGenesis+hpDay)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	for _, id := range ids {
		es, err := g.keeper.MinerUnbondingForTest(g.ctx, id)
		require.NoError(t, err)
		require.Len(t, es, 1)
		require.Equal(t, held, es[0].Amount)
		require.Equal(t, trios[id].payee, es[0].Recipient)
		require.Equal(t, hpGenesis+hpDay+hpHold, es[0].CompletionTime)
	}
	at(g, 1, hpGenesis+hpDay+hpHold)
	require.NoError(t, g.keeper.MatureUnbondingForTest(g.ctx))
	m, err := g.keeper.Miner.Get(g.ctx, ids[0])
	require.NoError(t, err)
	require.Equal(t, held, m.Stake, "an imported held entry still matures into the stake")
}

// The genesis checks whom a queue entry is owed to (types/genesis_stake.go::ValidateQueueIdentity): a
// withdrawal to the creator its miner id derives from, held pay to any account, under a miner id of the
// derived form; the import also holds a held recipient to this chain's prefix.
func TestHeldPayGenesisValidatesTheEntry(t *testing.T) {
	m := registeredMiner(t, 1, 1000)
	raw := []byte("hp-genesis-payee-20b")
	payee, err := initFixture(t).addressCodec.BytesToString(raw) // an account of this chain's prefix
	require.NoError(t, err)
	gen := func(held bool, recipient string) types.GenesisState {
		gs := *types.DefaultGenesis()
		gs.MinerMap = []types.Miner{m}
		gs.UnbondingQueue = []types.UnbondingEntry{{Seq: 0, MinerId: m.MinerId, Amount: 5, CompletionTime: 10, Recipient: recipient, Held: held}}
		return gs
	}
	gs := gen(true, payee)
	keeper.RequireValidButForTheMode(t, gs, "held pay is owed to the payee")
	gs = gen(false, payee)
	require.Error(t, keeper.ValidateButForTheMode(gs), "a withdrawal is owed to the creator its id derives from")
	gs = gen(true, payee)
	gs.UnbondingQueue[0].MinerId = "m-chosen"
	require.Error(t, keeper.ValidateButForTheMode(gs), "a held entry names a derived miner id")
	gs = gen(true, "dendra1nothing")
	require.Error(t, keeper.ValidateButForTheMode(gs), "a held entry is owed to an account")

	foreign, err := bech32.ConvertAndEncode("elsewhere", raw)
	require.NoError(t, err)
	gs = gen(true, foreign)
	keeper.RequireValidButForTheMode(t, gs, "any prefix passes Validate, which runs before the app sets one")
	f := initFixture(t)
	require.ErrorContains(t, f.keeper.InitGenesis(f.ctx, gs), "held entry", "the import pays this chain's accounts only")
	f = initFixture(t)
	require.NoError(t, f.keeper.InitGenesis(f.ctx, gen(true, payee)))
}
