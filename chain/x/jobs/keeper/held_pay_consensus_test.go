package keeper_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"testing"
	"time"

	"cosmossdk.io/collections"
	corestore "cosmossdk.io/core/store"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The held pay under the consensus lens (G120): what the queue may hold and walk, whom a held entry may be
// owed to, and the genesis that carries it.
//
// hpEntriesBound is the most held entries one miner holds when the end blocker keeps up. A pay joins the held
// entry of its miner that completes in the same slice of held_pay_seconds (held_pay.go::queueHeldPay), the
// slices being held_pay_seconds/48 wide, never under an hour: the entries still to come fall in at most 48 + 2
// slices. A held entry an obligation keeps waits for the next whole hour, joined to the held entry its miner
// already holds there, whatever the block that kept it (held_pay.go::keepHeld): at most three more.
const hpEntriesBound = 48 + 2 + 3

// hpBlockedBank is the mock bank plus the one rule of x/bank this bench needs: SendCoinsFromModuleToAccount
// refuses a blocked recipient ("is not allowed to receive funds"); the app blocks fee_collector, distribution
// and the two staking pools (app/app_config.go::blockAccAddrs). SendCoins, the account-to-account send
// SettlePay pays with, has no such check, as in the mock.
type hpBlockedBank struct {
	*mockBankKeeper
	blocked map[string]bool
	refused int
}

func (b *hpBlockedBank) SendCoinsFromModuleToAccount(ctx context.Context, mod string, to sdk.AccAddress, amt sdk.Coins) error {
	if b.blocked[string(to)] {
		b.refused++
		return fmt.Errorf("%s is not allowed to receive funds", to.String())
	}
	return b.mockBankKeeper.SendCoinsFromModuleToAccount(ctx, mod, to, amt)
}

func hpBlockedFixture(t *testing.T) (*fixture, *hpBlockedBank, string) {
	t.Helper()
	var bb *hpBlockedBank
	fcBz := authtypes.NewModuleAddress(authtypes.FeeCollectorName)
	f := initFixtureWithBank(t, func(m *mockBankKeeper, _ corestore.KVStoreService) types.BankKeeper {
		bb = &hpBlockedBank{mockBankKeeper: m, blocked: map[string]bool{string(fcBz): true}}
		return bb
	})
	fc, err := f.addressCodec.BytesToString(fcBz)
	require.NoError(t, err)
	return f, bb, fc
}

func hpEvents(f *fixture, kind string) int {
	n := 0
	for _, ev := range sdk.UnwrapSDKContext(f.ctx).EventManager().Events() {
		if ev.Type == kind {
			n++
		}
	}
	return n
}

func hpFreshEvents(f *fixture) {
	f.ctx = sdk.UnwrapSDKContext(f.ctx).WithEventManager(sdk.NewEventManager())
}

// hpHeldIndex checks the held index of a keeper (stake_queue.go::putUnbonding) against its queue: one key (miner,
// completion time, sequence) per held entry, none for a withdrawal or an exit, none left behind by an entry that left
// or moved. It returns the number of held entries.
func hpHeldIndex(t *testing.T, k keeper.Keeper, ctx context.Context) int {
	t.Helper()
	want, got := map[string]bool{}, map[string]bool{}
	require.NoError(t, k.UnbondingQueue.Walk(ctx, nil, func(seq uint64, e types.UnbondingEntry) (bool, error) {
		if e.Held {
			want[fmt.Sprintf("%s/%d/%d", e.MinerId, e.CompletionTime, seq)] = true
		}
		return false, nil
	}))
	require.NoError(t, k.UnbondingHeld.Walk(ctx, nil, func(key collections.Triple[string, int64, uint64]) (bool, error) {
		got[fmt.Sprintf("%s/%d/%d", key.K1(), key.K2(), key.K3())] = true
		return false, nil
	}))
	require.Equal(t, want, got, "the held index names the held entries of the queue, and nothing else")
	return len(want)
}

// hpHeldCount is the number of held entries of a miner.
func hpHeldCount(t *testing.T, f *fixture, id string) int {
	t.Helper()
	_, es := hpQueue(t, f, id)
	n := 0
	for _, e := range es {
		if e.Held {
			n++
		}
	}
	return n
}

// I, at the source. The payee of a miner is its payout address, else its operator (PayeeOf): a held entry is
// owed to one of them. The payout address refuses a module account (payoutAccount); the operator is held to
// the same check, at CreateMiner and at UpdateMiner, for every module account of the chain.
func TestHeldPayModuleAccountRefusedAsOperator(t *testing.T) {
	f, _, fc := hpBlockedFixture(t)
	hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	pt := payeeAccounts(t, f, "hpblk")
	id := deriveIDFor(t, f, pt.cold)
	_, err := srv.CreateMiner(f.ctx, &types.MsgCreateMiner{Creator: pt.cold, MinerId: id, Operator: fc, Stake: 0, EncPubkey: testEncPubkey})
	require.ErrorContains(t, err, "module fee_collector", "CreateMiner refuses a module account as operator")
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{Creator: pt.cold, MinerId: id, Operator: pt.hot, Stake: 0, EncPubkey: testEncPubkey})
	require.NoError(t, err)
	for _, name := range types.ChainModuleAccounts {
		addr, err := f.addressCodec.BytesToString(authtypes.NewModuleAddress(name))
		require.NoError(t, err)
		_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: pt.cold, MinerId: id, Operator: addr})
		require.ErrorContains(t, err, "module "+name, "UpdateMiner refuses module %s as operator", name)
	}
	m, err := f.keeper.Miner.Get(f.ctx, id)
	require.NoError(t, err)
	require.Equal(t, pt.hot, m.Operator)
}

// I, at maturity. A held entry whose recipient refuses the transfer (here fee_collector, as a chain written
// before the source check could hold it) never stays in the queue: it goes to its miner's stake while the
// miner is registered, else to the treasury, in the block it is due; the module holds as much as before, and no
// later block tries the send again.
func TestHeldPayRefusedSendLeavesTheQueue(t *testing.T) {
	for _, gone := range []bool{true, false} {
		t.Run(fmt.Sprintf("miner_gone=%v", gone), func(t *testing.T) {
			f, bb, fc := hpBlockedFixture(t)
			hpLaunch(t, f)
			hpSet(t, f, func(p *types.Params) { p.OpenPhase.HeldPayToStake = false }) // the payee path, registered or not
			if !gone {
				hpMiner(t, f, "kb", 0)
			}
			const n, amt = 40, uint64(5)
			due := hpGenesis + hpDay + hpHold
			for i := uint64(0); i < n; i++ {
				require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: i, MinerId: "kb", Amount: amt,
					CreationHeight: hpHeight, CompletionTime: due, Recipient: fc, Held: true}))
			}
			hpFund(f, n*amt)
			module, treasury := moduleUdndr(f), hpTreasury(t, f)
			for b := int64(0); b < 4; b++ {
				at(f, hpHeight+1+b, due+10+6*b)
				hpFreshEvents(f)
				bb.refused = 0
				require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
				q, left := hpQueue(t, f, "kb")
				t.Logf("gone=%v block=%d refused_sends=%d queue_len=%d queued=%d rerouted=%d", gone, b, bb.refused, len(left), q, hpEvents(f, "held_pay_rerouted"))
				require.Empty(t, left, "a refused held entry leaves the queue in the block it is due")
				if b == 0 {
					require.Equal(t, n, bb.refused)
					require.Equal(t, n, hpEvents(f, "held_pay_rerouted"))
				} else {
					require.Zero(t, bb.refused, "never tried again")
				}
			}
			require.Equal(t, module, moduleUdndr(f), "the coins never left the module")
			if gone {
				require.Equal(t, treasury+n*amt, hpTreasury(t, f), "a miner gone: to the treasury")
			} else {
				require.Equal(t, n*amt, hpStake(t, f, "kb"), "a registered miner: to its stake")
				require.Equal(t, treasury, hpTreasury(t, f))
			}
			hpBacked(t, f)
		})
	}
}

// I, at scale: the refused sends are tried once each, never again, whatever their number.
func TestHeldPayRefusedSendCostOnce(t *testing.T) {
	for _, k := range []uint64{1000, 5000} {
		t.Run(fmt.Sprint(k), func(t *testing.T) {
			f, bb, fc := hpBlockedFixture(t)
			hpLaunch(t, f)
			due := hpGenesis + hpDay + hpHold
			for i := uint64(0); i < k; i++ {
				require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: i, MinerId: "gone", Amount: 1,
					CreationHeight: hpHeight, CompletionTime: due, Recipient: fc, Held: true}))
			}
			hpFund(f, k)
			total, blocks := 0, int64(0)
			for ; blocks < 200; blocks++ {
				at(f, hpHeight+1+blocks, due+6*blocks)
				bb.refused = 0
				s := time.Now()
				require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
				el := time.Since(s)
				total += bb.refused
				_, left := hpQueue(t, f, "gone")
				if blocks < 3 {
					t.Logf("stuck k=%d block=%d refused_sends=%d queue_len=%d elapsed=%s", k, blocks, bb.refused, len(left), el)
				}
				if len(left) == 0 {
					break
				}
			}
			t.Logf("k=%d drained in %d blocks, %d sends tried", k, blocks+1, total)
			require.Equal(t, int(k), total, "each refused entry is tried once")
			require.Equal(t, k, hpTreasury(t, f))
		})
	}
}

// I, at genesis: a held entry owed to a module account is refused by the validation and by the import, as the
// source refuses such a payee.
func TestHeldPayGenesisRefusesAModuleRecipient(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	id := deriveIDFor(t, f, ssAddr20(t, f, "hp-gen-creator"))
	entry := func(to string) types.UnbondingEntry {
		return types.UnbondingEntry{Seq: 7, MinerId: id, Amount: 5, CreationHeight: 1, CompletionTime: hpGenesis + hpHold, Recipient: to, Held: true}
	}
	ok := *gs
	ok.UnbondingQueue = []types.UnbondingEntry{entry(ssAddr20(t, f, "hp-gen-payee"))}
	keeper.RequireValidButForTheMode(t, ok, "a held entry owed to an account")
	g := initFixture(t)
	at(g, 0, hpGenesis)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, ok))
	for _, name := range types.ChainModuleAccounts {
		addr, err := f.addressCodec.BytesToString(authtypes.NewModuleAddress(name))
		require.NoError(t, err)
		bad := *gs
		bad.UnbondingQueue = []types.UnbondingEntry{entry(addr)}
		require.ErrorContains(t, keeper.ValidateButForTheMode(bad), "module "+name, "Validate refuses a held entry owed to module %s", name)
		g := initFixture(t)
		at(g, 0, hpGenesis)
		require.ErrorContains(t, g.keeper.InitGenesis(g.ctx, bad), "module "+name, "InitGenesis too")
	}
}

// B: CreateMiner and UpdateMiner accept an operator of any length the codec accepts (here 28 bytes), and held
// pay is then owed to it: the validation and the import accept that state, which the chain reaches, so the
// chain's own export validates (genesis_stake.go: "a genesis must accept the state the chain it is exported from
// can reach").
func TestHeldPayOddOperatorExportValidates(t *testing.T) {
	for _, odd := range []bool{false, true} {
		t.Run(fmt.Sprintf("odd_operator=%v", odd), func(t *testing.T) {
			f := initFixture(t)
			hpLaunch(t, f)
			srv := keeper.NewMsgServerImpl(f.keeper)
			var ids, colds []string
			for _, seed := range []string{"o1", "o2", "o3"} {
				pt := payeeAccounts(t, f, "hp"+seed)
				coldBz, err := f.addressCodec.StringToBytes(pt.cold)
				require.NoError(t, err)
				f.bank.setBalance(sdk.AccAddress(coldBz), hpCoins(10_000_000))
				id := deriveIDFor(t, f, pt.cold)
				_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{Creator: pt.cold, MinerId: id, Operator: pt.hot, Stake: 0, EncPubkey: testEncPubkey})
				require.NoError(t, err)
				ids, colds = append(ids, id), append(colds, pt.cold)
			}
			oddOp := ""
			if odd {
				raw := []byte("operator-of-28-bytes________")
				require.Len(t, raw, 28)
				var err error
				oddOp, err = f.addressCodec.BytesToString(raw)
				require.NoError(t, err)
				_, err = srv.UpdateMiner(f.ctx, &types.MsgUpdateMiner{Creator: colds[0], MinerId: ids[0], Operator: oddOp})
				require.NoError(t, err, "UpdateMiner accepts a canonical operator of 28 bytes, as ValidateMinerAccounts does")
			}
			commits := map[string]string{}
			for _, id := range ids {
				commits[id] = "1,2,3"
			}
			hpJob(t, f, "jV", 10_001, commits)
			_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "jV"})
			require.NoError(t, err)
			gs, err := f.keeper.ExportGenesis(f.ctx)
			require.NoError(t, err)
			require.Len(t, gs.UnbondingQueue, 3)
			if odd {
				_, es := hpQueue(t, f, ids[0])
				require.Equal(t, oddOp, es[0].Recipient, "held pay owed to the operator of 28 bytes")
			}
			keeper.RequireValidButForTheMode(t, gs, "the chain's export validates")
			g := initFixture(t)
			at(g, 0, hpGenesis+hpDay)
			require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
			gs2, err := g.keeper.ExportGenesis(g.ctx)
			require.NoError(t, err)
			keeper.RequireValidButForTheMode(t, gs2, "and so does the export of the import")
		})
	}
}

// I and B, the three readers agree on a module account: a genesis miner whose operator is one, or a held entry
// owed to one, is refused by the validation and by the import alike, as CreateMiner and UpdateMiner refuse it.
func TestHeldPayModuleOperatorRefusedByValidateAndImport(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	pt := payeeAccounts(t, f, "hpodd")
	coldBz, err := f.addressCodec.StringToBytes(pt.cold)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(coldBz), hpCoins(10_000_000))
	id := deriveIDFor(t, f, pt.cold)
	_, err = srv.CreateMiner(f.ctx, &types.MsgCreateMiner{Creator: pt.cold, MinerId: id, Operator: pt.hot, Stake: 0, EncPubkey: testEncPubkey})
	require.NoError(t, err)
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	fc, err := f.addressCodec.BytesToString(authtypes.NewModuleAddress(authtypes.FeeCollectorName))
	require.NoError(t, err)

	miner := *gs
	miner.MinerMap = append([]types.Miner(nil), gs.MinerMap...)
	for i := range miner.MinerMap {
		if miner.MinerMap[i].MinerId == id {
			miner.MinerMap[i].Operator = fc
		}
	}
	held := *gs
	held.UnbondingQueue = []types.UnbondingEntry{{Seq: 3, MinerId: id, Amount: 5, CreationHeight: 1,
		CompletionTime: hpGenesis + hpHold, Recipient: fc, Held: true}}
	for _, bad := range []struct {
		name string
		gs   types.GenesisState
	}{{"operator", miner}, {"held recipient", held}} {
		vErr := keeper.ValidateButForTheMode(bad.gs)
		g := initFixture(t)
		at(g, 0, hpGenesis+hpDay)
		iErr := keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, bad.gs)
		t.Logf("%s fee_collector: Validate=%v InitGenesis=%v", bad.name, vErr, iErr)
		require.ErrorContains(t, vErr, "module fee_collector", "%s: Validate refuses it", bad.name)
		require.ErrorContains(t, iErr, "module fee_collector", "%s: InitGenesis refuses it as well", bad.name)
	}
}

// A, per miner: the held entries of a miner that works without a pause (an obligation always open) stay under
// hpEntriesBound, whatever the number of pays, and every pay is kept to the unit.
func TestHeldPayQueueBoundedPerMiner(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	payee := hpMiner(t, f, "busy", 0)
	o := p.OpenPhaseOrZero()
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jL", types.Job{JobId: "jL", MinerId: "busy", State: "open+paid+optimistic", Fee: 2}))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jL", 1))
	hpFund(f, 1)
	// Three holds of 14 days, a block a minute, one pay an hour at a minute that changes from hour to hour, so
	// that the entries come due at every phase of the hour.
	const hours = 3 * 336
	most := 0
	for m := int64(0); m < hours*60; m++ {
		at(f, hpHeight+m, hpGenesis+hpDay+m*60)
		if m%60 == (m/60*7)%60 {
			require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "busy", payee, 1, o, "j"))
			hpFund(f, 1)
		}
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
		if m%10 == 0 {
			n := hpHeldCount(t, f, "busy")
			most = max(most, n)
			require.LessOrEqual(t, n, hpEntriesBound, "minute %d", m)
		}
	}
	q, _ := hpQueue(t, f, "busy")
	t.Logf("%d pays, at most %d held entries at once, %d queued", hours, most, q)
	require.Equal(t, uint64(hours), q, "every pay kept, to the unit")
	require.Equal(t, uint64(hours)+1, moduleUdndr(f), "the module holds every pay and the held fee, nothing else")
	// The obligation ends: everything matures into the stake.
	require.NoError(t, f.keeper.HeldFee.Remove(f.ctx, "jL"))
	for b := int64(0); b < 4; b++ {
		at(f, hpHeight+hours*60+b, hpGenesis+hpDay+hours*3600+hpHold+2*3600+b)
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	}
	require.Equal(t, uint64(hours), hpStake(t, f, "busy"))
}

// The per-block bound must not let failing entries hold every place: withdrawals whose send fails (here owed to
// fee_collector, which no signer is), due first and more than a block handles, stay in the queue, whole, and
// are tried again at the next block behind the entries already due, so that a withdrawal that can be paid is
// paid in the next block all the same.
func TestHeldPayFailedWithdrawalsNeverStarveTheQueue(t *testing.T) {
	f, bb, fc := hpBlockedFixture(t)
	hpLaunch(t, f)
	due := hpGenesis + hpDay + hpHold
	const stuck = 250
	for i := uint64(0); i < stuck; i++ {
		require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: i, MinerId: "w", Amount: 7,
			CreationHeight: hpHeight, CompletionTime: due - 1, Recipient: fc}))
	}
	payee := ssAddr20(t, f, "hp-wd-payee")
	hpZero(t, f, payee)
	require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: stuck, MinerId: "v", Amount: 9,
		CreationHeight: hpHeight, CompletionTime: due, Recipient: payee}))
	hpFund(f, 7*stuck+9)
	for b := int64(0); b < 2; b++ {
		at(f, hpHeight+1+b, due+6*b)
		bb.refused = 0
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
		q, _ := hpQueue(t, f, "w")
		t.Logf("block %d: refused %d, paid %d, stuck still queued %d", b, bb.refused, ssBal(t, f, payee), q)
		require.Equal(t, uint64(7*stuck), q, "kept whole, never confiscated")
		require.LessOrEqual(t, bb.refused, 200, "at most a block's places")
	}
	require.Equal(t, uint64(9), ssBal(t, f, payee), "the payable withdrawal is paid by the second block")
}

// A, the review's backlog: n pays queued at once for a miner that stays obligated. They are one entry, and each
// hourly pass handles a bounded number of entries; at the first pause, the whole backlog matures.
func TestHeldPayKeptBacklogBoundedPerHour(t *testing.T) {
	for _, n := range []int{1000, 20000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			f := initFixture(t)
			p := hpLaunch(t, f)
			payee := hpMiner(t, f, "busy", 0)
			o := p.OpenPhaseOrZero()
			for i := 0; i < n; i++ {
				require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "busy", payee, 1, o, "j"))
			}
			hpFund(f, uint64(n))
			require.NoError(t, f.keeper.Job.Set(f.ctx, "jL", types.Job{JobId: "jL", MinerId: "busy", State: "open+paid+optimistic", Fee: 2}))
			require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jL", 1))
			hpFund(f, 1)
			due := hpGenesis + hpDay + hpHold
			for round := 0; round < 3; round++ {
				at(f, hpHeight+1+int64(round), due+int64(round)*3600)
				hpFreshEvents(f)
				require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
				kept := hpEvents(f, "stake_unbonding_held")
				q, es := hpQueue(t, f, "busy")
				t.Logf("n=%d round=%d kept_in_one_call=%d queue_len=%d queued=%d", n, round, kept, len(es), q)
				require.LessOrEqual(t, kept, hpEntriesBound)
				require.LessOrEqual(t, len(es), hpEntriesBound)
				require.Equal(t, uint64(n), q, "none matured, none lost: the miner is obligated")
			}
			require.NoError(t, f.keeper.HeldFee.Remove(f.ctx, "jL"))
			at(f, hpHeight+10, due+3*3600)
			hpFreshEvents(f)
			require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
			require.LessOrEqual(t, hpEvents(f, "held_pay_staked"), hpEntriesBound)
			require.Equal(t, uint64(n), hpStake(t, f, "busy"), "the whole backlog matures at the pause")
		})
	}
}

// A, per block: the end blocker handles at most 200 due entries (as jobExpiryMaxPerBlock bounds the expiries),
// lowest completion time and sequence first; the rest stays due for the next block, none is lost.
func TestHeldPayMatureBoundedPerBlock(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	hpSet(t, f, func(p *types.Params) { p.OpenPhase.HeldPayToStake = false })
	const n = 450
	due := hpGenesis + hpDay + hpHold
	payees := make([]string, n)
	for i := 0; i < n; i++ {
		payees[i] = ssAddr20(t, f, fmt.Sprintf("hp-pb-%03d", i))
		hpZero(t, f, payees[i])
		require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: uint64(i), MinerId: fmt.Sprintf("g%03d", i),
			Amount: 3, CreationHeight: hpHeight, CompletionTime: due - int64(i%2), Recipient: payees[i], Held: true}))
	}
	hpFund(f, 3*n)
	left := func() int {
		total, err := f.keeper.UnbondingTotal(f.ctx)
		require.NoError(t, err)
		return int(total / 3)
	}
	for b, want := range []int{250, 50, 0} {
		at(f, hpHeight+1+int64(b), due+int64(b))
		hpFreshEvents(f)
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
		t.Logf("block %d: paid %d, left %d", b, hpEvents(f, "held_pay_paid"), left())
		require.Equal(t, want, left(), "block %d", b)
		if b == 0 {
			// The order of the time index: the odd sequences, due a second earlier, first.
			require.Equal(t, uint64(3), ssBal(t, f, payees[399]), "seq 399, the 200th odd one, paid")
			require.Zero(t, ssBal(t, f, payees[401]), "seq 401 waits")
			require.Zero(t, ssBal(t, f, payees[0]), "seq 0, due a second later, waits")
		}
	}
	require.Equal(t, uint64(3), ssBal(t, f, payees[449]))
	require.Equal(t, uint64(3), ssBal(t, f, payees[0]))
}

// A, the transaction side: the gas of a finalization that convicts an outlier, and of a withdrawal, no longer
// grows with the miner's pays: the walks of the queue read at most hpEntriesBound held entries. The k=3 semantic
// settlement this test once measured is retired since G154; FinalizeJob is the path that convicts an outlier now.
func TestHeldPayGasBoundedByHeldBacklog(t *testing.T) {
	gas := map[int][2]uint64{}
	for _, n := range []int{0, 1000, 10000} {
		f := initFixture(t)
		p := hpLaunch(t, f)
		o := p.OpenPhaseOrZero()
		srv := keeper.NewMsgServerImpl(f.keeper)
		for _, id := range []string{"ka", "kb", "kc"} {
			hpMiner(t, f, id, 0)
		}
		m, _ := stakeMiner(t, f, 7, 1000)
		start := hpGenesis + hpDay
		for i := 0; i < n; i++ {
			// Spread over one hold, so that every slice of it holds an entry.
			at(f, hpHeight, start+int64(i)*hpHold/int64(n))
			require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "kc", "payee-unused", 1, o, "j"))
			require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, m.MinerId, "payee-unused", 1, o, "j"))
		}
		hpFund(f, 2*uint64(n))
		at(f, hpHeight+1, start+hpHold-1)
		hpJob(t, f, "j2", 10_001, map[string]string{"ka": "1,2,3", "kb": "1,2,3", "kc": "-1,-2,-3"})
		ctx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
		_, err := srv.FinalizeJob(ctx, &types.MsgFinalizeJob{Creator: ssAddr20(t, f, "hp-any"), JobId: "j2"})
		require.NoError(t, err)
		uctx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
		before := hpHeldCount(t, f, m.MinerId)
		_, err = srv.UnbondStake(uctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
		require.NoError(t, err)
		gas[n] = [2]uint64{ctx.GasMeter().GasConsumed(), uctx.GasMeter().GasConsumed()}
		t.Logf("held pays=%d held entries=%d gas finalize_outlier=%d unbond_stake=%d", n, before, gas[n][0], gas[n][1])
		require.LessOrEqual(t, before, hpEntriesBound)
	}
	for i := 0; i < 2; i++ {
		require.LessOrEqual(t, gas[10000][i], gas[1000][i]+gas[1000][i]/10, "ten times the pays, the same walk")
	}
}

// D: the held-pay paths give the same state whatever Go's map order: one scenario (Payout, FinalizeJob then Payout
// with an outlier that forfeits, SettlePay, maturity), run many times, digest of the export and the bank.
func hpScenarioDigest(t *testing.T) string {
	f := initFixture(t)
	hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	for _, id := range []string{"ka", "kb", "kc"} {
		hpMiner(t, f, id, 0)
	}
	hpMiner(t, f, "kd", 30*dndr)
	hpJob(t, f, "j1", 10_001, hpSame("ka", "kb", "kc"))
	_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "j1"})
	require.NoError(t, err)
	at(f, hpHeight+1, hpGenesis+hpDay+10)
	hpJob(t, f, "j2", 10_001, map[string]string{"ka": "1,2,3", "kb": "1,2,3", "kc": "-1,-2,-3"})
	_, err = srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{Creator: ssAddr20(t, f, "hp-any"), JobId: "j2"})
	require.NoError(t, err)
	_, err = srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "j2"})
	require.NoError(t, err)
	at(f, hpHeight+2, hpGenesis+hpDay+20)
	client := hpJob(t, f, "j3", 0, hpSame("ka", "kb", "kd"))
	cbz, err := f.addressCodec.StringToBytes(client)
	require.NoError(t, err)
	f.bank.setBalance(sdk.AccAddress(cbz), hpCoins(3001))
	_, err = srv.SettlePay(f.ctx, &types.MsgSettlePay{Creator: client, JobId: "j3", Amount: 3001})
	require.NoError(t, err)
	at(f, hpHeight+3, hpGenesis+hpDay+hpHold+30)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	bz, err := gs.Marshal()
	require.NoError(t, err)
	h := sha256.New()
	h.Write(bz)
	keys := make([]string, 0, len(f.bank.bal))
	for k := range f.bank.bal {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte(k + "=" + f.bank.bal[k].String() + ";"))
	}
	h.Write([]byte(f.bank.mod[types.ModuleName].String()))
	h.Write([]byte(f.bank.burned.String()))
	return hex.EncodeToString(h.Sum(nil))
}

func TestHeldPayDeterministicUnderMapOrder(t *testing.T) {
	first := hpScenarioDigest(t)
	for i := 1; i < 25; i++ {
		require.Equal(t, first, hpScenarioDigest(t), "run %d", i)
	}
	t.Logf("25 runs, one digest %s", first)
}

// D: export, import, export again: the queue comes back entry for entry (held flag, amount, recipient,
// completion time, sequence), a held entry an obligation keeps, a withdrawal and the held pay of a miner that
// left included.
func TestHeldPayGenesisRoundTripExact(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	srv := keeper.NewMsgServerImpl(f.keeper)
	var ids []string
	colds := map[string]string{}
	for _, seed := range []string{"r1", "r2", "r3"} {
		pt := payeeAccounts(t, f, "hpt"+seed)
		id := registerWithPayee(t, f, srv, pt, 0)
		ids = append(ids, id)
		colds[id] = pt.cold
	}
	commits := map[string]string{}
	for _, id := range ids {
		commits[id] = "1,2,3"
	}
	hpJob(t, f, "jR1", 10_001, commits)
	_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "jR1"})
	require.NoError(t, err)
	at(f, hpHeight+1, hpGenesis+hpDay+100)
	hpJob(t, f, "jR2", 20_003, commits)
	_, err = srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: "jR2"})
	require.NoError(t, err)
	m2, err := f.keeper.Miner.Get(f.ctx, ids[2])
	require.NoError(t, err)
	require.NoError(t, f.keeper.CreditStakeForTest(f.ctx, &m2, 5*dndr))
	hpFund(f, 5*dndr)
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: colds[ids[2]], MinerId: ids[2], Amount: dndr})
	require.NoError(t, err)
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jL", types.Job{JobId: "jL", MinerId: ids[0], State: "open+paid+optimistic", Fee: 2}))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jL", 1))
	hpFund(f, 1)
	at(f, hpHeight+2, hpGenesis+hpDay+hpHold+3600)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	_, err = srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: colds[ids[1]], MinerId: ids[1]})
	require.NoError(t, err)

	gs1, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs1)
	g := initFixture(t)
	at(g, 0, hpGenesis+hpDay+hpHold+3600)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs1))
	gs2, err := g.keeper.ExportGenesis(g.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs2)
	norm := func(es []types.UnbondingEntry) []string {
		out := make([]string, 0, len(es))
		for _, e := range es {
			out = append(out, fmt.Sprintf("seq=%d miner=%s amt=%d done=%d to=%s held=%v", e.Seq, e.MinerId, e.Amount, e.CompletionTime, e.Recipient, e.Held))
		}
		return out
	}
	a, b := norm(gs1.UnbondingQueue), norm(gs2.UnbondingQueue)
	for _, l := range a {
		t.Log(l)
	}
	require.Equal(t, a, b, "the queue survives export, import, export")
	heldN := 0
	for _, e := range gs2.UnbondingQueue {
		if e.Held {
			heldN++
		}
	}
	require.Positive(t, heldN)
	t1, err := f.keeper.UnbondingTotal(f.ctx)
	require.NoError(t, err)
	t2, err := g.keeper.UnbondingTotal(g.ctx)
	require.NoError(t, err)
	require.Equal(t, t1, t2)
	p1, _ := f.keeper.Pools.Get(f.ctx)
	p2, _ := g.keeper.Pools.Get(g.ctx)
	require.Equal(t, p1, p2)
}

// hpObligated registers miners without stake, each obligated by a held fee on a job it is the primary of
// (stake_queue.go::obligationFreezeFloor), and returns their payees.
func hpObligated(t *testing.T, f *fixture, ids []string) []string {
	t.Helper()
	payees := make([]string, len(ids))
	for i, id := range ids {
		payees[i] = hpMiner(t, f, id, 0)
		job := "jL" + id
		require.NoError(t, f.keeper.Job.Set(f.ctx, job, types.Job{JobId: job, MinerId: id, State: "open+paid+optimistic", Fee: 2}))
		require.NoError(t, f.keeper.HeldFee.Set(f.ctx, job, 1))
		hpFund(f, 1)
	}
	return payees
}

// hpHeldJoined is the held entries of a miner. It fails when two of them complete at the same whole hour, the
// time a kept entry waits for, where keepHeld joins every kept entry of the miner.
func hpHeldJoined(t *testing.T, f *fixture, id string) []types.UnbondingEntry {
	t.Helper()
	_, es := hpQueue(t, f, id)
	var held []types.UnbondingEntry
	hours := map[int64]bool{}
	for _, e := range es {
		if !e.Held {
			continue
		}
		held = append(held, e)
		if e.CompletionTime%3600 == 0 {
			require.False(t, hours[e.CompletionTime], "miner %s holds two held entries completing at the whole hour %d", id, e.CompletionTime)
			hours[e.CompletionTime] = true
		}
	}
	return held
}

// N1 of the consensus review, the mechanism. The held entries of a miner that an obligation keeps within one clock
// hour join into one entry at the next whole hour, whatever the block that keeps them (held_pay.go::keepHeld). Here
// 300 entries come due at once, more than one end block handles (stake_queue.go::unbondingMaxPerBlock), so that
// the two entries of most miners are kept in two blocks, and a third entry of s000 comes due ten minutes later.
// The joined entry is owed to the recipient of its newer part (the higher sequence, the latest pay), even when
// the older part comes due after it (inv); a withdrawal of s001 due at that whole hour is never joined.
func TestHeldPaySameHourKeptEntriesJoined(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	const n = 150
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("s%03d", i)
	}
	hpObligated(t, f, append(append([]string(nil), ids...), "inv"))
	older, newer, newest := ssAddr20(t, f, "hp-n1-older"), ssAddr20(t, f, "hp-n1-newer"), ssAddr20(t, f, "hp-n1-newest")
	hour := (hpGenesis+hpDay+hpHold)/3600*3600 + 3600
	due, next := hour+60, hour+3600
	var total uint64
	put := func(seq uint64, id string, amt uint64, done int64, to string, held bool) {
		require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: seq, MinerId: id, Amount: amt,
			CreationHeight: hpHeight, CompletionTime: done, Recipient: to, Held: held}))
		hpFund(f, amt)
		total += amt
	}
	for i, id := range ids {
		put(uint64(i), id, 1+uint64(i), due, older, true)
		put(uint64(n+i), id, 1000+uint64(i), due, newer, true)
	}
	put(2*n, ids[0], 7, due+600, newest, true)
	put(2*n+1, ids[1], 11, next, older, false)
	put(2*n+3, "inv", 5, due-2, newer, true)
	put(2*n+2, "inv", 3, due-1, older, true)
	module := moduleUdndr(f)
	check := func(done int64) {
		t.Helper()
		for i, id := range ids {
			es := hpHeldJoined(t, f, id)
			want, to := 1+uint64(i)+1000+uint64(i), newer
			if i == 0 {
				want, to = want+7, newest
			}
			require.Len(t, es, 1, "miner %s: its kept entries are one entry", id)
			require.Equal(t, done, es[0].CompletionTime, "miner %s", id)
			require.Equal(t, want, es[0].Amount, "miner %s: every part, to the unit", id)
			require.Equal(t, to, es[0].Recipient, "miner %s: owed to the payee of its latest pay", id)
		}
		es := hpHeldJoined(t, f, "inv")
		require.Len(t, es, 1)
		require.Equal(t, uint64(8), es[0].Amount)
		require.Equal(t, newer, es[0].Recipient, "the newer part names the recipient, whatever the order it came due in")
		_, all := hpQueue(t, f, ids[1])
		var wd []types.UnbondingEntry
		for _, e := range all {
			if !e.Held {
				wd = append(wd, e)
			}
		}
		require.Len(t, wd, 1, "the withdrawal of s001 stays apart")
		require.Equal(t, uint64(11), wd[0].Amount)
		require.Equal(t, older, wd[0].Recipient)
		require.Equal(t, done, wd[0].CompletionTime)
		q, err := f.keeper.UnbondingTotal(f.ctx)
		require.NoError(t, err)
		require.Equal(t, total, q, "nothing created, nothing lost")
		require.Equal(t, module, moduleUdndr(f), "nothing left the module")
		require.Equal(t, n+1, hpHeldIndex(t, f.keeper, f.ctx))
	}
	for b, now := range []int64{due, due + 60, due + 600} {
		at(f, hpHeight+1+int64(b), now)
		hpFreshEvents(f)
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
		t.Logf("block %d at +%ds: kept %d", b, now-due, hpEvents(f, "stake_unbonding_held"))
		require.LessOrEqual(t, hpEvents(f, "stake_unbonding_held"), 200)
	}
	check(next)
	// The next whole hour: every kept entry is due at once and kept again, still one per miner.
	for b := int64(0); b < 2; b++ {
		at(f, hpHeight+4+b, next+60*b)
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	}
	check(next + 3600)
}

// N1 of the consensus review, at scale: 250 obligated miners, one pay an hour each, a hold of 12 hours (12 slices
// of an hour, held_pay.go::heldPaySlice), a block every two minutes, for 36 hours. From the first maturity on,
// more than unbondingMaxPerBlock entries come due at each whole hour, so that the kept entries of a miner are
// handled in different blocks: they still join, so that no miner ever holds more held entries than its slices,
// two more and three kept ones (hpEntriesBound for this hold), nor two at one whole hour, and every pay is kept to
// the unit. When the obligations end, the kept entries mature into the stakes.
func TestHeldPayKeptEntriesJoinedAcrossBlocks(t *testing.T) {
	const miners, hours, blockSec, bound = 250, 36, int64(120), 12 + 2 + 3
	f := initFixture(t)
	hpLaunch(t, f)
	o := hpSet(t, f, func(p *types.Params) { p.OpenPhase.HeldPaySeconds = 12 * 3600 }).OpenPhaseOrZero()
	ids := make([]string, miners)
	for i := range ids {
		ids[i] = fmt.Sprintf("m%04d", i)
	}
	payees := hpObligated(t, f, ids)
	start := hpGenesis + hpDay
	var pays uint64
	worst, most, handled := 0, 0, 0
	h := hpHeight
	var now int64
	for hr := int64(0); hr < hours; hr++ {
		for b := int64(0); b < 3600/blockSec; b++ {
			h++
			now = start + hr*3600 + b*blockSec
			at(f, h, now)
			hpFreshEvents(f)
			for i := range ids {
				if off := int64(i*37) % 3600; off >= b*blockSec && off < (b+1)*blockSec {
					require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, ids[i], payees[i], 1, o, "j"))
					hpFund(f, 1)
					pays++
				}
			}
			require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
			kept := hpEvents(f, "stake_unbonding_held")
			most, handled = max(most, kept), handled+kept
		}
		for _, id := range ids {
			n := len(hpHeldJoined(t, f, id))
			worst = max(worst, n)
			require.LessOrEqual(t, n, bound, "hour %d, miner %s", hr, id)
		}
		hpHeldIndex(t, f.keeper, f.ctx)
	}
	t.Logf("%d pays, %d entries kept, at most %d in one block, at most %d held entries for one miner", pays, handled, most, worst)
	require.Equal(t, 200, most, "a whole hour fills a block and spills into the next: the case the review found")
	q, err := f.keeper.UnbondingTotal(f.ctx)
	require.NoError(t, err)
	require.Equal(t, pays, q, "every pay still queued: every miner is obligated")
	// The obligations end: at the next whole hour every kept entry matures into its miner's stake.
	for _, id := range ids {
		require.NoError(t, f.keeper.HeldFee.Remove(f.ctx, "jL"+id))
	}
	end := (now/3600 + 1) * 3600
	for b := int64(0); b < 3; b++ {
		h++
		at(f, h, end+60*b)
		require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	}
	var staked uint64
	for _, id := range ids {
		staked += hpStake(t, f, id)
		for _, e := range hpHeldJoined(t, f, id) {
			require.Greater(t, e.CompletionTime, end+120, "miner %s: a due held entry left", id)
		}
	}
	q, err = f.keeper.UnbondingTotal(f.ctx)
	require.NoError(t, err)
	t.Logf("after the obligations: %d staked, %d still queued", staked, q)
	require.Positive(t, staked)
	require.Equal(t, pays, staked+q, "every pay in a stake or in the queue, to the unit")
	require.Equal(t, pays+miners, moduleUdndr(f), "the module holds every pay and the held fees, nothing else")
}

// hpKeepGas is the gas of one end block that keeps the due held entry of each of four obligated miners, read on an
// infinite meter set on its context (an end block runs unmetered: this is the store work it does, which nobody pays
// for). Each miner may already hold a held entry at the next whole hour (target), and its queue may hold, besides,
// held slices still to come and withdrawals or exits. The entries the block handles carry the same sequences in
// every case, so that only the rest of the queue changes.
func hpKeepGas(t *testing.T, target bool, slices, others int) (uint64, int) {
	t.Helper()
	f := initFixture(t)
	hpLaunch(t, f)
	ids := []string{"g0", "g1", "g2", "g3"}
	payees := hpObligated(t, f, ids)
	now := hpGenesis + hpDay + hpHold + 600
	hour := (now/3600 + 1) * 3600
	var seq uint64
	put := func(i int, done int64, held bool) {
		require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: seq, MinerId: ids[i], Amount: 1,
			CreationHeight: hpHeight, CompletionTime: done, Recipient: payees[i], Held: held}))
		hpFund(f, 1)
		seq++
	}
	for i := range ids {
		put(i, now-1, true)
	}
	if target {
		for i := range ids {
			put(i, hour, true)
		}
	}
	for i := range ids {
		for j := 0; j < slices; j++ {
			put(i, now+1007+int64(j)*25200, true) // the slices of R189 still to come, never at a whole hour
		}
		for j := 0; j < others; j++ {
			put(i, now+14*hpDay+int64(j), false)
		}
	}
	at(f, hpHeight+5, now)
	hpFreshEvents(f)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
	require.NoError(t, f.keeper.MatureUnbondingForTest(ctx))
	return ctx.GasMeter().GasConsumed(), hpEvents(f, "stake_unbonding_held")
}

// N4 of the consensus review, the end block. A held entry an obligation keeps joins the held entry its miner holds at
// the next whole hour, which held_pay.go::heldAt looks for. It walked the miner's whole queue for it, one time-index
// read per entry: its held slices, its withdrawals (stake.max_unbonding_entries, at most 100) and its exits, which
// nothing bounds (DeleteMiner queues with no limit, stake_queue.go::enqueueUnbonding), once per obligated miner and per
// hour. It reads the held index at (miner, hour) instead: keeping an entry costs the same gas whatever else the queue
// of its miner holds, the target found or not.
func TestHeldPayHeldAtCostIndependentOfTheQueue(t *testing.T) {
	for _, target := range []bool{false, true} {
		empty, kept := hpKeepGas(t, target, 0, 0)
		require.Equal(t, 4, kept)
		var gas []uint64
		for _, c := range []struct{ slices, others int }{{50, 7}, {50, 100}, {50, 1100}} {
			g, kept := hpKeepGas(t, target, c.slices, c.others)
			t.Logf("keep target_found=%v held_slices=%d withdrawals_and_exits=%d kept=%d gas=%d gas_with_an_empty_queue=%d",
				target, c.slices, c.others, kept, g, empty)
			require.Equal(t, 4, kept)
			gas = append(gas, g)
		}
		for _, g := range gas {
			require.Equal(t, empty, g, "keeping a held entry costs the same whatever the rest of its miner's queue")
		}
	}
}

// hpPayGas is the gas of a pay that joins the newest held entry of its miner (held_pay.go::queueHeldPay), the miner
// holding `slices` older held entries and, queued after its newest held entry, `others` withdrawals or exits.
func hpPayGas(t *testing.T, slices, others int) uint64 {
	t.Helper()
	f := initFixture(t)
	p := hpLaunch(t, f)
	payee := hpMiner(t, f, "pg", 0)
	now := hpGenesis + hpDay + 600
	due := now + hpHold
	var seq uint64
	put := func(done int64, held bool) {
		require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: seq, MinerId: "pg", Amount: 1,
			CreationHeight: hpHeight, CompletionTime: done, Recipient: payee, Held: held}))
		hpFund(f, 1)
		seq++
	}
	for j := slices; j > 0; j-- {
		put(due-int64(j)*25200, true)
	}
	put(due-10, true) // the newest held entry, in the slice of the pay to come
	for j := 0; j < others; j++ {
		put(now+14*hpDay+int64(j), false)
	}
	at(f, hpHeight+1, now)
	ctx := sdk.UnwrapSDKContext(f.ctx).WithGasMeter(storetypes.NewInfiniteGasMeter())
	require.NoError(t, f.keeper.QueueHeldPayForTest(ctx, "pg", payee, 1, p.OpenPhaseOrZero(), "j"))
	hpFund(f, 1)
	require.Equal(t, slices+1, hpHeldCount(t, f, "pg"), "the pay joined the newest held entry")
	return ctx.GasMeter().GasConsumed()
}

// N4 of the consensus review, the pay. A pay joins the newest held entry of its miner when both complete in one slice
// (held_pay.go::newestHeld). newestHeld walked the miner's queue down from its newest entry, through every withdrawal
// and exit queued since that held entry, in the transaction that pays or in the end block (antievasion.go::releaseHeld).
// It reads the held index alone: a pay costs the same gas whatever the miner queued besides its held pay.
func TestHeldPayNewestHeldCostIndependentOfTheQueue(t *testing.T) {
	for _, slices := range []int{0, 50} {
		alone := hpPayGas(t, slices, 0)
		var gas []uint64
		for _, others := range []int{7, 100, 1100} {
			g := hpPayGas(t, slices, others)
			t.Logf("pay held_slices=%d withdrawals_and_exits=%d gas=%d gas_with_held_pay_alone=%d", slices, others, g, alone)
			gas = append(gas, g)
		}
		for _, g := range gas {
			require.Equal(t, alone, g, "a pay costs the same whatever its miner queued besides its held pay")
		}
	}
}

// N2 of the consensus review: two kept held entries of one miner whose sum passes uint64 (out of reach of the
// supply, a fabricated genesis only) are not joined: each waits apart at the next whole hour, to the unit, and the
// end block goes on.
func TestHeldPayKeptJoinNeverOverflows(t *testing.T) {
	f := initFixture(t)
	hpLaunch(t, f)
	hpObligated(t, f, []string{"ov"})
	to := ssAddr20(t, f, "hp-ov-payee")
	hour := (hpGenesis+hpDay+hpHold)/3600*3600 + 3600
	const half = uint64(1) << 63
	for seq := uint64(0); seq < 2; seq++ {
		require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: seq, MinerId: "ov", Amount: half,
			CreationHeight: hpHeight, CompletionTime: hour + 60, Recipient: to, Held: true}))
	}
	at(f, hpHeight+1, hour+60)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx), "the end block goes on")
	_, es := hpQueue(t, f, "ov")
	require.Len(t, es, 2, "kept apart")
	for _, e := range es {
		require.True(t, e.Held)
		require.Equal(t, half, e.Amount)
		require.Equal(t, hour+3600, e.CompletionTime)
	}
}

// N4: the held index follows the queue through every path that writes it, and an import rebuilds it. Pays queued
// and joined (Payout), the forfeit of a finalized committee's outlier, a withdrawal and an exit,
// entries an obligation keeps from whole hour to whole hour, a held entry that matures into the stake, one whose
// recipient refuses it (rerouted), then an export and an import, after which a kept entry joins an imported one at
// its whole hour (heldAt) and a pay joins the newest imported one (newestHeld), both read from the rebuilt index.
// After each step the index names exactly the held entries of the queue, and each block moves no coin it does not
// account for.
func TestHeldPayHeldIndexFollowsTheQueue(t *testing.T) {
	f, _, fc := hpBlockedFixture(t)
	hpLaunch(t, f)
	o := hpSet(t, f, func(p *types.Params) { p.OpenPhase.HeldPaySeconds = 12 * 3600 }).OpenPhaseOrZero() // slices of an hour
	srv := keeper.NewMsgServerImpl(f.keeper)
	cold, payee := map[string]string{}, map[string]string{}
	var miners []string
	for _, seed := range []string{"ka", "kb", "kc", "kd"} {
		pt := payeeAccounts(t, f, "hpi"+seed)
		stake := uint64(0)
		if seed == "kd" {
			stake = 5 * dndr
		}
		id := registerWithPayee(t, f, srv, pt, stake)
		miners = append(miners, id)
		cold[id], payee[id] = pt.cold, pt.payee
	}
	ka, kb, kc, kd := miners[0], miners[1], miners[2], miners[3]
	base := (hpGenesis+hpDay)/3600*3600 + 3600 // a whole hour
	whole := base + 46800                      // the whole hour that follows the first slice of the pays
	h := hpHeight
	move := func(c *fixture, now int64) {
		h++
		at(c, h, now)
	}
	held := func(c *fixture, want int, what string) {
		t.Helper()
		require.Equal(t, want, hpHeldIndex(t, c.keeper, c.ctx), what)
	}
	// What the module owes for stake and held pay, less what it holds: an end block that pays a recipient lowers both.
	owed := func(c *fixture) int64 {
		t.Helper()
		holdings, err := c.keeper.ModuleStakeHoldingsForTest(c.ctx)
		require.NoError(t, err)
		return int64(holdings+hpTreasury(t, c)) - int64(moduleUdndr(c))
	}
	mature := func(c *fixture) {
		t.Helper()
		before := owed(c)
		hpFreshEvents(c)
		require.NoError(t, c.keeper.MatureUnbondingForTest(c.ctx))
		require.Equal(t, before, owed(c), "the end block moves no coin it does not account for")
	}
	pay := func(job string, commits map[string]string, finalize bool) {
		t.Helper()
		hpJob(t, f, job, 10_001, commits)
		if finalize { // the committee's finalization convicts the outlier first; Payout then pays the majority
			_, err := srv.FinalizeJob(f.ctx, &types.MsgFinalizeJob{Creator: ssAddr20(t, f, "hp-any"), JobId: job})
			require.NoError(t, err)
		}
		_, err := srv.Payout(f.ctx, &types.MsgPayout{Creator: ssAddr20(t, f, "hp-any"), JobId: job})
		require.NoError(t, err)
	}
	move(f, base+100)
	pay("jI1", hpSame(ka, kb, kc), false)
	held(f, 3, "a pay queues one held entry per miner")
	move(f, base+200)
	pay("jI2", hpSame(ka, kb, kc), false)
	held(f, 3, "a pay in the same slice joins it")
	move(f, base+3700)
	pay("jI3", hpSame(ka, kb, kd), false)
	held(f, 6, "a pay in the next slice is a new entry")
	move(f, base+3800)
	pay("jI4", map[string]string{ka: "1,2,3", kb: "1,2,3", kc: "-1,-2,-3"}, true)
	held(f, 5, "the outlier forfeits its held entry, the others join theirs")
	_, kcQueue := hpQueue(t, f, kc)
	require.Empty(t, kcQueue)
	move(f, base+3900)
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: cold[kd], MinerId: kd, Amount: dndr})
	require.NoError(t, err)
	held(f, 5, "a withdrawal is not held pay")
	// ka is obligated from here on: its due held entries wait from whole hour to whole hour.
	require.NoError(t, f.keeper.Job.Set(f.ctx, "jIL", types.Job{JobId: "jIL", MinerId: ka, State: "open+paid+optimistic", Fee: 2}))
	require.NoError(t, f.keeper.HeldFee.Set(f.ctx, "jIL", 1))
	hpFund(f, 1)
	move(f, base+45000)
	mature(f)
	held(f, 4, "kb's first entry matures into its stake, ka's waits at the whole hour")
	require.Positive(t, hpStake(t, f, kb))
	_, err = srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: cold[kd], MinerId: kd})
	require.NoError(t, err)
	held(f, 4, "an exit is not held pay")
	require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: 1000, MinerId: kd, Amount: 5,
		CreationHeight: h, CompletionTime: whole, Recipient: fc, Held: true}))
	hpFund(f, 5)
	move(f, whole)
	mature(f)
	require.Equal(t, 1, hpEvents(f, "held_pay_rerouted"))
	held(f, 4, "ka's kept entry moves to the next whole hour, the refused entry leaves")
	// A pay of kb just before the export: its newest held entry, in the slice of a pay to come.
	move(f, whole+30)
	require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, kb, payee[kb], 3, o, "jI5"))
	hpFund(f, 3)
	held(f, 5, "a pay in a new slice")
	kaSum, es := hpQueue(t, f, ka)
	require.Len(t, es, 2)
	require.Equal(t, whole+3600, es[0].CompletionTime, "the older part waits at the next whole hour")
	require.Less(t, es[1].CompletionTime, whole+1800, "the newer part comes due before the hour")

	gs, err := f.keeper.ExportGenesis(f.ctx)
	require.NoError(t, err)
	keeper.RequireValidButForTheMode(t, gs)
	g := initFixture(t)
	at(g, 0, whole+40)
	require.NoError(t, keeper.InitGenesisButForTheMode(t, g.keeper, g.ctx, *gs))
	held(g, 5, "the import rebuilds the held index from the queue")
	hpFund(g, moduleUdndr(f))
	hpZero(t, g, payee[kd])
	move(g, whole+1800)
	mature(g)
	held(g, 2, "ka's newer part joins the imported one, kb's matures, kd's is paid")
	es = hpHeldJoined(t, g, ka)
	require.Len(t, es, 1, "the kept entry joins the imported entry at the whole hour")
	require.Equal(t, whole+3600, es[0].CompletionTime)
	require.Equal(t, kaSum, es[0].Amount, "both parts, to the unit")
	require.Positive(t, ssBal(t, g, payee[kd]), "the held pay of a miner that left goes to its payee")
	move(g, whole+1810)
	require.NoError(t, g.keeper.QueueHeldPayForTest(g.ctx, kb, payee[kb], 4, o, "jI6"))
	es = hpHeldJoined(t, g, kb)
	require.Len(t, es, 1, "the pay joins the newest imported held entry")
	require.Equal(t, uint64(7), es[0].Amount)
	held(g, 2, "a pay that joins adds no entry")
}

// The held index is derived from the queue. Were it ever to name a withdrawal (no writer does:
// TestHeldPayHeldIndexFollowsTheQueue checks them), neither reader would take it: a kept entry passes it over
// (heldAt) and a pay never joins it (newestHeld), so that held pay joins held pay alone.
func TestHeldPayHeldIndexNeverJoinsAWithdrawal(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	payees := hpObligated(t, f, []string{"wx"})
	now := hpGenesis + hpDay + hpHold + 600
	hour := (now/3600 + 1) * 3600
	due := now + hpHold
	put := func(seq uint64, done int64, held bool) {
		require.NoError(t, f.keeper.PutUnbondingForTest(f.ctx, types.UnbondingEntry{Seq: seq, MinerId: "wx", Amount: 10 + seq,
			CreationHeight: hpHeight, CompletionTime: done, Recipient: payees[0], Held: held}))
		hpFund(f, 10+seq)
	}
	put(0, now-1, true)
	put(1, hour, false)
	put(2, due-5, false)
	require.NoError(t, f.keeper.UnbondingSeq.Set(f.ctx, 3))
	require.NoError(t, f.keeper.UnbondingHeld.Set(f.ctx, collections.Join3("wx", hour, uint64(1))))
	require.NoError(t, f.keeper.UnbondingHeld.Set(f.ctx, collections.Join3("wx", due-5, uint64(2))))
	at(f, hpHeight+1, now)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "wx", payees[0], 7, p.OpenPhaseOrZero(), "j"))
	hpFund(f, 7)
	_, es := hpQueue(t, f, "wx")
	require.Len(t, es, 4, "the kept entry waits apart, the pay is a new entry")
	want := map[uint64]string{0: fmt.Sprintf("held amt=10 done=%d", hour), 1: fmt.Sprintf("withdrawal amt=11 done=%d", hour),
		2: fmt.Sprintf("withdrawal amt=12 done=%d", due-5), 3: fmt.Sprintf("held amt=7 done=%d", due)}
	for _, e := range es {
		kind := "withdrawal"
		if e.Held {
			kind = "held"
		}
		require.Equal(t, want[e.Seq], fmt.Sprintf("%s amt=%d done=%d", kind, e.Amount, e.CompletionTime), "seq %d", e.Seq)
	}
}

// A pay joins the held entry of the highest sequence, the one the last pay queued, not the one that completes last
// (held_pay.go::newestHeld): once held_pay_seconds is shortened, a new entry completes before an older one, and the
// next pay in its slice joins the new one.
func TestHeldPayPayJoinsTheNewestEntryNotTheLatest(t *testing.T) {
	f := initFixture(t)
	p := hpLaunch(t, f)
	payee := hpMiner(t, f, "nw", 0)
	now := hpGenesis + hpDay
	require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "nw", payee, 1, p.OpenPhaseOrZero(), "a"))
	short := hpSet(t, f, func(p *types.Params) { p.OpenPhase.HeldPaySeconds = 24 * 3600 }).OpenPhaseOrZero()
	at(f, hpHeight+1, now+3600)
	require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "nw", payee, 2, short, "b"))
	at(f, hpHeight+2, now+3610)
	require.NoError(t, f.keeper.QueueHeldPayForTest(f.ctx, "nw", payee, 4, short, "c"))
	hpFund(f, 7)
	_, es := hpQueue(t, f, "nw")
	require.Len(t, es, 2, "the third pay joined an entry")
	require.Equal(t, now+hpHold, es[0].CompletionTime)
	require.Equal(t, uint64(1), es[0].Amount, "the entry that completes last is not the newest")
	require.Equal(t, uint64(6), es[1].Amount, "the pay joined the newest entry")
	require.Equal(t, 2, hpHeldIndex(t, f.keeper, f.ctx))
}
