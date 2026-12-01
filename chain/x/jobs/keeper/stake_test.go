package keeper_test

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	corestore "cosmossdk.io/core/store"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Benches of the epoch-16 stake (G57): keeper/stake.go, stake_queue.go, msg_server_stake.go and the
// slash of slash_miner.go over the queue.

const dndr = uint64(1_000_000)

// at moves the fixture to a height and a block time.
func at(f *fixture, h int64, unix int64) {
	f.ctx = sdk.UnwrapSDKContext(f.ctx).WithBlockHeight(h).WithBlockTime(time.Unix(unix, 0).UTC())
}

// stakeMiner registers a miner whose creator is a real address of the fixture's codec, funds it and
// puts its bond in the module, as CreateMiner leaves it.
func stakeMiner(t *testing.T, f *fixture, seed byte, stake uint64) (types.Miner, sdk.AccAddress) {
	t.Helper()
	raw := make([]byte, 20)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	addr, err := f.addressCodec.BytesToString(raw)
	require.NoError(t, err)
	id, err := types.DeriveMinerID(raw)
	require.NoError(t, err)
	m := types.Miner{MinerId: id, Creator: addr, Operator: addr, Stake: stake, EncPubkey: testEncPubkey}
	require.NoError(t, f.keeper.Miner.Set(f.ctx, id, m))
	require.NoError(t, f.keeper.MinerRegisteredHeight.Set(f.ctx, id, 0))
	f.bank.mod[types.ModuleName] = f.bank.mod[types.ModuleName].Add(sdk.NewCoin("udndr", math.NewIntFromUint64(stake)))
	f.bank.setBalance(sdk.AccAddress(raw), sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(1_000_000*dndr))))
	return m, sdk.AccAddress(raw)
}

func moduleUdndr(f *fixture) uint64 {
	return f.bank.mod[types.ModuleName].AmountOf("udndr").Uint64()
}

// The single writer: no production file of the keeper assigns Miner.Stake outside stake.go.
func TestStakeHasASingleWriter(t *testing.T) {
	assign := regexp.MustCompile(`\.Stake\s*(\+|-)?=[^=]`)
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	var offenders []string
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") || n == "stake.go" {
			continue
		}
		src, err := os.ReadFile(n)
		require.NoError(t, err)
		for i, line := range strings.Split(string(src), "\n") {
			if assign.MatchString(line) {
				offenders = append(offenders, fmt.Sprintf("%s:%d: %s", n, i+1, strings.TrimSpace(line)))
			}
		}
	}
	require.Empty(t, offenders, "Miner.Stake is written only by setMinerStake (stake.go)")
}

// A miner at 10 000 DNDR among twelve at 200 takes the primary slot of the work draw and the first
// seat of the jury about as often as each of them, not almost always.
func TestStakeCapsDrawAndJury(t *testing.T) {
	f := initFixture(t)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	big, _ := stakeMiner(t, f, 1, 10_000*dndr)
	var work, jury []keeper.MinerWeightForTest
	work = append(work, keeper.MinerWeightForTest{ID: big.MinerId, Stake: f.keeper.DrawWeightForTest(f.ctx, big.MinerId, big, p)})
	jury = f.keeper.AppendJurorForTest(f.ctx, jury, big.MinerId, big)
	for i := 0; i < 12; i++ {
		m, _ := stakeMiner(t, f, byte(30+i*3), 200*dndr)
		work = append(work, keeper.MinerWeightForTest{ID: m.MinerId, Stake: f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p)})
		jury = f.keeper.AppendJurorForTest(f.ctx, jury, m.MinerId, m)
	}
	require.Equal(t, 200*dndr, work[0].Stake)
	require.Equal(t, 200*dndr, jury[0].Stake)
	const draws = 2600
	var workFirst, juryFirst int
	for s := 0; s < draws; s++ {
		seed := fmt.Sprintf("seed-%d", s)
		if keeper.SelectWorkForTest(seed, work, 1)[0] == big.MinerId {
			workFirst++
		}
		if keeper.DrawJuryForTest(seed, "job", jury, 1)[0] == big.MinerId {
			juryFirst++
		}
	}
	// Fair share is 1/13 (200 of 2600); twice that is the bar, far below the near-certainty of a
	// fifty-fold weight.
	require.Less(t, workFirst, 2*draws/13, "work draw")
	require.Less(t, juryFirst, 2*draws/13, "jury draw")
}

// The tallies weigh as the draw does.
func TestStakeJuryTallyWeightIsCapped(t *testing.T) {
	f := initFixture(t)
	require.Equal(t, 200*dndr, f.keeper.JuryWeightOfForTest(f.ctx, 10_000*dndr))
	require.Equal(t, 50*dndr, f.keeper.JuryWeightOfForTest(f.ctx, 50*dndr))
}

// The deterrence guard per miner: the smallest S with a*l*S > (10000-a)*10000*fee.
func TestStakeNashGuardPerMiner(t *testing.T) {
	f := initFixture(t)
	p := keeper.RedundantTestParams()
	p.VerificationMode = 1
	p.AuditSampleBps = 1000
	p.SlashLeakBps = 8000
	// 9000*10000*1000 / (1000*8000) = 11250, strict: 11251.
	require.Equal(t, uint64(11251), keeper.NashMinStakeForTest(1000, p))
	m, _ := stakeMiner(t, f, 1, 11250)
	require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, 1000))
	m.Stake = 11251
	require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, 1000))
	// Redundant mode: dormant, as before.
	p.VerificationMode = 0
	m.Stake = 1
	require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, 1000))
}

// The OpenJob guard passes when some miner that could be drawn covers the fee with its own stake: the
// largest stake decides. With an audit of 10 % and a slash of 80 %, a fee F asks for floor(11.25 F) + 1.
func TestStakeNashReferenceIsTheLargestStake(t *testing.T) {
	f := initFixture(t)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.VerificationMode, p.AuditSampleBps, p.SlashLeakBps = 1, 1000, 8000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	stakeMiner(t, f, 1, 300)
	stakeMiner(t, f, 40, 9000)
	stakeMiner(t, f, 80, 50)
	require.Equal(t, uint64(8989), keeper.NashMinStakeForTest(799, p))
	require.True(t, f.keeper.NashCoveredForTest(f.ctx, p, 799), "the 9000 stake covers a fee asking for 8989")
	require.False(t, f.keeper.NashCoveredForTest(f.ctx, p, 800), "nobody covers a fee asking for 9001")
}

// The newcomer rules: a newcomer weighs the entry weight, is drawn only for jobs up to the price cap,
// and its jobs are audited at the newcomer rate, for newcomer_seconds after registration.
func TestStakeNewcomer(t *testing.T) {
	f := initFixture(t)
	at(f, 10, 1_000_000)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.Stake.NewcomerSeconds = 7 * 24 * 3600
	p.Stake.NewcomerMaxFeeUdndr = 2 * dndr
	p.Stake.NewcomerAuditBps = 10000
	p.VerificationMode = 1
	p.AuditSampleBps = 1000
	p.SlashLeakBps = 8000
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	m, _ := stakeMiner(t, f, 1, 150*dndr)
	require.NoError(t, f.keeper.MinerRegisteredTime.Set(f.ctx, m.MinerId, 1_000_000))
	require.Equal(t, 5*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p))
	require.True(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, 2*dndr))
	require.False(t, f.keeper.CoversJobForTest(f.ctx, m.MinerId, m, p, 2*dndr+1))
	require.Equal(t, uint64(10000), f.keeper.NewcomerAuditBpsForTest(f.ctx, m.MinerId))
	// One second before the end, still a newcomer; at the end, not any more.
	at(f, 11, 1_000_000+7*24*3600-1)
	require.Equal(t, 5*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p))
	at(f, 12, 1_000_000+7*24*3600)
	require.Equal(t, 150*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p))
	require.Equal(t, uint64(0), f.keeper.NewcomerAuditBpsForTest(f.ctx, m.MinerId))
}

// The required stake ramps in a straight line during the open phase and is min_stake after it.
func TestStakeRequiredStakeRamp(t *testing.T) {
	p := keeper.RedundantTestParams()
	p.MinStake = 30 * dndr
	p.OpenPhase = &types.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0, RampStartTime: 1000, RampEndTime: 2000, EndTime: 3000}
	keeper.RequireValidButForTheMode(t, p)
	require.Equal(t, uint64(0), keeper.RequiredStakeForTest(p, 999))
	require.Equal(t, uint64(0), keeper.RequiredStakeForTest(p, 1000))
	require.Equal(t, 15*dndr, keeper.RequiredStakeForTest(p, 1500))
	require.Equal(t, 30*dndr, keeper.RequiredStakeForTest(p, 2000))
	require.Equal(t, 30*dndr, keeper.RequiredStakeForTest(p, 3000))
	p.OpenPhase.Enabled = false
	require.Equal(t, 30*dndr, keeper.RequiredStakeForTest(p, 1500))
}

// The held pay of the open phase: a share of the pay of a miner below the required stake, none above.
func TestStakeHeldPayShare(t *testing.T) {
	f := initFixture(t)
	p := keeper.RedundantTestParams()
	p.MinStake = 30 * dndr
	p.OpenPhase = &types.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0, RampStartTime: 0, RampEndTime: 1, EndTime: 5000, HeldPayBps: 2500, HeldPaySeconds: 100}
	keeper.RequireValidButForTheMode(t, p)
	require.Equal(t, uint64(250), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: 1}, 1000, 10))
	require.Equal(t, uint64(0), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: 30 * dndr}, 1000, 10))
	require.Equal(t, uint64(0), f.keeper.HeldPayShareForTest(p, types.Miner{Stake: 1}, 1000, 5000))
}

func TestStakeParamsValidate(t *testing.T) {
	p := keeper.RedundantTestParams()
	keeper.RequireValidButForTheMode(t, p)
	for name, mut := range map[string]func(*types.Params){
		"no stake group":     func(p *types.Params) { p.Stake = nil },
		"draw cap 0":         func(p *types.Params) { p.Stake.DrawCapUdndr = 0 },
		"jury cap 0":         func(p *types.Params) { p.Stake.JuryCapUdndr = 0 },
		"unbonding 0":        func(p *types.Params) { p.Stake.UnbondingSeconds = 0 },
		"entries 0":          func(p *types.Params) { p.Stake.MaxUnbondingEntries = 0 },
		"entry weight > cap": func(p *types.Params) { p.Stake.ZeroStakeDrawWeightUdndr = p.Stake.DrawCapUdndr + 1 },
		"open phase no end":  func(p *types.Params) { p.OpenPhase = &types.OpenPhaseParams{Enabled: true} },
		"ramp after end": func(p *types.Params) {
			p.OpenPhase = &types.OpenPhaseParams{Enabled: true, RampStartTime: 1, RampEndTime: 9, EndTime: 5}
		},
		"entry above min": func(p *types.Params) {
			p.OpenPhase = &types.OpenPhaseParams{Enabled: true, EntryStakeUdndr: p.MinStake + 1, EndTime: 5}
		},
		"held pay no time": func(p *types.Params) { p.OpenPhase = &types.OpenPhaseParams{Enabled: true, EndTime: 5, HeldPayBps: 1} },
		"cap of zero": func(p *types.Params) {
			p.RegistrationCap = &types.RegistrationCapParams{Enabled: true, WindowSeconds: 60}
		},
		"cap window 0": func(p *types.Params) {
			p.RegistrationCap = &types.RegistrationCapParams{Enabled: true, CapPerWindow: 1}
		},
		"card without attestor": func(p *types.Params) { p.CardProof = &types.CardProofParams{RequiredForDraw: true} },
	} {
		q := keeper.RedundantTestParams()
		st := *q.Stake
		q.Stake = &st
		mut(&q)
		require.Error(t, keeper.ValidateButForTheMode(q), name)
	}
}

// Unbond: the stake drops at once, the creator is paid at the completion second and not before.
func TestStakeUnbondMaturesAtTheSecond(t *testing.T) {
	f := initFixture(t)
	at(f, 5, 1_000_000)
	srv := keeper.NewMsgServerImpl(f.keeper)
	m, addr := stakeMiner(t, f, 1, 1000)
	before := f.bank.balOf(addr).AmountOf("udndr").Uint64()
	total := moduleUdndr(f)

	// 0 < amount <= stake, refused by the message server's own guard (the queue's refusal of 0 is a second line).
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 0})
	require.ErrorContains(t, err, "amount must be above 0 and at most the stake")
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1001})
	require.ErrorContains(t, err, "amount must be above 0 and at most the stake")
	other, _ := stakeMiner(t, f, 90, 1)
	_, err = srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: other.Creator, MinerId: m.MinerId, Amount: 1})
	require.Error(t, err, "only the creator moves the stake")

	res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
	require.NoError(t, err)
	require.Equal(t, uint64(600), res.Stake)
	require.Equal(t, int64(1_000_000+14*24*3600), res.CompletionTime)
	got, _ := f.keeper.Miner.Get(f.ctx, m.MinerId)
	require.Equal(t, uint64(600), got.Stake)
	h, _ := f.keeper.ModuleStakeHoldingsForTest(f.ctx)
	require.Equal(t, uint64(1000+1), h, "stakes plus queue")

	at(f, 6, res.CompletionTime-1)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, before, f.bank.balOf(addr).AmountOf("udndr").Uint64())
	at(f, 7, res.CompletionTime)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, before+400, f.bank.balOf(addr).AmountOf("udndr").Uint64())
	require.Equal(t, total+1-400, moduleUdndr(f))
	es, _ := f.keeper.MinerUnbondingForTest(f.ctx, m.MinerId)
	require.Empty(t, es)
}

// ctxBank pays a module-to-account send into the block's store, as the real x/bank does: a send made in a
// cached context that is never written back is lost. The in-memory mock ignores the context, so it cannot
// tell a payment written to the block from one the cache dropped.
type ctxBank struct {
	*mockBankKeeper
	svc corestore.KVStoreService
}

func ctxBankPaidKey(to sdk.AccAddress) []byte { return []byte("test_ctx_bank_paid/" + to.String()) }

func (b *ctxBank) SendCoinsFromModuleToAccount(ctx context.Context, moduleName string, to sdk.AccAddress, amt sdk.Coins) error {
	if err := b.mockBankKeeper.SendCoinsFromModuleToAccount(ctx, moduleName, to, amt); err != nil {
		return err
	}
	kv := b.svc.OpenKVStore(ctx)
	return kv.Set(ctxBankPaidKey(to), []byte(math.NewIntFromUint64(b.paid(ctx, to)).Add(amt.AmountOf("udndr")).String()))
}

// paid is what the block's store says the account was paid, 0 when nothing was written.
func (b *ctxBank) paid(ctx context.Context, to sdk.AccAddress) uint64 {
	bz, err := b.svc.OpenKVStore(ctx).Get(ctxBankPaidKey(to))
	if err != nil || bz == nil {
		return 0
	}
	v, ok := math.NewIntFromString(string(bz))
	if !ok {
		return 0
	}
	return v.Uint64()
}

// The payment of a mature entry reaches the block: matureUnbonding sends in a cached context and writes it
// back once the send succeeded.
func TestStakeUnbondPaymentIsWrittenToTheBlock(t *testing.T) {
	var cb *ctxBank
	f := initFixtureWithBank(t, func(m *mockBankKeeper, svc corestore.KVStoreService) types.BankKeeper {
		cb = &ctxBank{mockBankKeeper: m, svc: svc}
		return cb
	})
	at(f, 5, 1_000_000)
	srv := keeper.NewMsgServerImpl(f.keeper)
	m, addr := stakeMiner(t, f, 1, 1000)
	res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
	require.NoError(t, err)
	at(f, 6, res.CompletionTime)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, uint64(400), cb.paid(f.ctx, addr), "the payment is in the block, not only in a dropped cache")
	es, _ := f.keeper.MinerUnbondingForTest(f.ctx, m.MinerId)
	require.Empty(t, es)
}

// A payment that fails keeps the entry for the next block.
func TestStakeUnbondFailedPaymentKeepsTheEntry(t *testing.T) {
	f := initFixture(t)
	at(f, 5, 1_000_000)
	srv := keeper.NewMsgServerImpl(f.keeper)
	m, addr := stakeMiner(t, f, 1, 1000)
	res, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
	require.NoError(t, err)
	f.bank.mod[types.ModuleName] = sdk.NewCoins() // the module cannot pay
	at(f, 6, res.CompletionTime)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	es, _ := f.keeper.MinerUnbondingForTest(f.ctx, m.MinerId)
	require.Len(t, es, 1)
	f.bank.mod[types.ModuleName] = sdk.NewCoins(sdk.NewCoin("udndr", math.NewInt(400)))
	before := f.bank.balOf(addr).AmountOf("udndr").Uint64()
	at(f, 7, res.CompletionTime+1)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, before+400, f.bank.balOf(addr).AmountOf("udndr").Uint64())
}

// At most stake.max_unbonding_entries entries per miner.
func TestStakeUnbondEntryLimit(t *testing.T) {
	f := initFixture(t)
	at(f, 5, 1_000_000)
	srv := keeper.NewMsgServerImpl(f.keeper)
	m, _ := stakeMiner(t, f, 1, 1000)
	p, _ := f.keeper.Params.Get(f.ctx)
	for i := uint64(0); i < p.Stake.MaxUnbondingEntries; i++ {
		_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1})
		require.NoError(t, err)
	}
	_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 1})
	require.Error(t, err)
}

// AddStake moves coins from the creator and raises the stake; the creator only.
func TestStakeAdd(t *testing.T) {
	f := initFixture(t)
	srv := keeper.NewMsgServerImpl(f.keeper)
	m, addr := stakeMiner(t, f, 1, 1000)
	before := f.bank.balOf(addr).AmountOf("udndr").Uint64()
	res, err := srv.AddStake(f.ctx, &types.MsgAddStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 500})
	require.NoError(t, err)
	require.Equal(t, uint64(1500), res.Stake)
	require.Equal(t, before-500, f.bank.balOf(addr).AmountOf("udndr").Uint64())
	_, err = srv.AddStake(f.ctx, &types.MsgAddStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 0})
	require.Error(t, err)
	other, _ := stakeMiner(t, f, 90, 1)
	_, err = srv.AddStake(f.ctx, &types.MsgAddStake{Creator: other.Creator, MinerId: m.MinerId, Amount: 1})
	require.Error(t, err)
}

// A withdrawal at or after the job froze still answers for the fault; one before it does not. A slash
// that needs only part of an entry takes that part and leaves the rest queued.
func TestStakeSlashReachesTheQueue(t *testing.T) {
	for _, tc := range []struct {
		name         string
		unbondAt     int64
		bps          uint64
		wantStake    uint64
		wantQueue    uint64
		wantTreasury uint64
	}{
		{"withdrawn after the freeze", 20, 10000, 0, 0, 1000},
		{"withdrawn at the freeze height", 10, 10000, 0, 0, 1000},
		{"withdrawn before the freeze", 5, 10000, 0, 400, 600},
		// 80 % of the base 600 + 400: the stake first (600), then 200 of the entry, which keeps 200.
		{"a slash that takes part of an entry", 20, 8000, 0, 200, 800},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := initFixture(t)
			srv := keeper.NewMsgServerImpl(f.keeper)
			m, _ := stakeMiner(t, f, 1, 1000)
			require.NoError(t, f.keeper.JobPoolFreezeHeight.Set(f.ctx, "j", 10))
			at(f, tc.unbondAt, 1_000_000)
			_, err := srv.UnbondStake(f.ctx, &types.MsgUnbondStake{Creator: m.Creator, MinerId: m.MinerId, Amount: 400})
			require.NoError(t, err)
			at(f, 30, 1_000_100)
			holdBefore, _ := f.keeper.ModuleStakeHoldingsForTest(f.ctx)
			m, _ = f.keeper.Miner.Get(f.ctx, m.MinerId)
			job := types.Job{JobId: "j", MinerId: m.MinerId}
			require.NoError(t, f.keeper.SlashForTest(f.ctx, &m, tc.bps, &job, 0, false))
			got, _ := f.keeper.Miner.Get(f.ctx, m.MinerId)
			require.Equal(t, tc.wantStake, got.Stake)
			es, _ := f.keeper.MinerUnbondingForTest(f.ctx, m.MinerId)
			var q uint64
			for _, e := range es {
				q += e.Amount
			}
			require.Equal(t, tc.wantQueue, q)
			pools, _ := f.keeper.Pools.Get(f.ctx)
			require.Equal(t, tc.wantTreasury, pools.Treasury)
			holdAfter, _ := f.keeper.ModuleStakeHoldingsForTest(f.ctx)
			require.Equal(t, holdBefore, holdAfter+pools.Treasury, "what left the stakes and the queue went to the treasury")
		})
	}
}

// Without a queue entry the slash is the one before epoch 16, to the unit.
func TestStakeSlashWithoutQueueIsUnchanged(t *testing.T) {
	f := initFixture(t)
	m, _ := stakeMiner(t, f, 1, 100007)
	require.NoError(t, f.keeper.SlashForTest(f.ctx, &m, 3333, nil, 0, false))
	got, _ := f.keeper.Miner.Get(f.ctx, m.MinerId)
	require.Equal(t, uint64(100007-100007*3333/10000), got.Stake)
}

// Exit and eviction queue the bond instead of refunding it at once.
func TestStakeExitGoesThroughTheQueue(t *testing.T) {
	f := initFixture(t)
	at(f, 5, 1_000_000)
	srv := keeper.NewMsgServerImpl(f.keeper)
	m, addr := stakeMiner(t, f, 1, 1000)
	before := f.bank.balOf(addr).AmountOf("udndr").Uint64()
	_, err := srv.DeleteMiner(f.ctx, &types.MsgDeleteMiner{Creator: m.Creator, MinerId: m.MinerId})
	require.NoError(t, err)
	require.Equal(t, before, f.bank.balOf(addr).AmountOf("udndr").Uint64(), "not refunded at once")
	es, _ := f.keeper.MinerUnbondingForTest(f.ctx, m.MinerId)
	require.Len(t, es, 1)
	require.Equal(t, uint64(1000), es[0].Amount)
	at(f, 6, es[0].CompletionTime)
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
	require.Equal(t, before+1000, f.bank.balOf(addr).AmountOf("udndr").Uint64())
}

// The restitution credit goes through the single writer and refuses an overflow.
func TestStakeCredit(t *testing.T) {
	f := initFixture(t)
	m, _ := stakeMiner(t, f, 1, 10)
	require.NoError(t, f.keeper.CreditStakeForTest(f.ctx, &m, 5))
	got, _ := f.keeper.Miner.Get(f.ctx, m.MinerId)
	require.Equal(t, uint64(15), got.Stake)
	got.Stake = ^uint64(0)
	require.Error(t, f.keeper.CreditStakeForTest(f.ctx, &got, 1))
}

// A juror holding 10 000 DNDR votes invalid alone against two jurors at 200: the capped tally does not
// let it decide (antievasion.go::auditVerdictTally weighs through juryWeightOf).
func TestStakeAuditTallyIsCapped(t *testing.T) {
	f := initFixture(t)
	big, _ := stakeMiner(t, f, 1, 10_000*dndr)
	a, _ := stakeMiner(t, f, 40, 200*dndr)
	b, _ := stakeMiner(t, f, 80, 200*dndr)
	require.NoError(t, f.keeper.AnchorCommitteeForTest(f.ctx, "j", big.MinerId+","+a.MinerId+","+b.MinerId))
	for id, verdict := range map[string]string{big.MinerId: "0", a.MinerId: "1", b.MinerId: "1"} {
		require.NoError(t, f.keeper.Commit.Set(f.ctx, "j__verdict__"+id, types.Commit{ResultCommit: verdict}))
	}
	cheated, valid := f.keeper.AuditVerdictTallyForTest(f.ctx, "j", "primary")
	require.False(t, cheated)
	require.True(t, valid)
}

// During the open phase CreateMiner accepts the entry stake; outside it, min_stake.
func TestStakeCreateMinerReadsTheRequiredStake(t *testing.T) {
	f := initFixture(t)
	at(f, 5, 1_000_000)
	srv := keeper.NewMsgServerImpl(f.keeper)
	p, _ := f.keeper.Params.Get(f.ctx)
	create := func(seed byte, stake uint64) error {
		_, err := lateMinerErr(t, f, srv, seed, stake)
		return err
	}
	require.Error(t, create(1, p.MinStake-1))
	p.OpenPhase = &types.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0, RampStartTime: 2_000_000, RampEndTime: 3_000_000, EndTime: 3_000_000}
	// With the phase on, the entry weight may not exceed min_stake (types/params_stake.go::validateEpoch16): the
	// fixture's min_stake of 1000 takes the entry weight down to it, which this bench of CreateMiner does not read.
	p.Stake.ZeroStakeDrawWeightUdndr = p.MinStake
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	require.NoError(t, create(1, 0))
	at(f, 6, 3_000_000)
	require.Error(t, create(40, p.MinStake-1), "the phase ended by itself")
}

func lateMinerErr(t *testing.T, f *fixture, srv types.MsgServer, seed byte, stake uint64) (string, error) {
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
	return id, err
}

// matureQueue moves the fixture past the unbonding delay and pays what is due, as the end blocker
// does. Since epoch 16 an exit or an eviction queues the bond before the creator gets it back.
func matureQueue(t *testing.T, f *fixture) {
	t.Helper()
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	sdkCtx := sdk.UnwrapSDKContext(f.ctx)
	f.ctx = sdkCtx.WithBlockTime(sdkCtx.BlockTime().Add(time.Duration(p.Stake.UnbondingSeconds) * time.Second))
	require.NoError(t, f.keeper.MatureUnbondingForTest(f.ctx))
}

// The open phase ends by itself at end_time: after it, a miner below min_stake loses the entry weight
// floor and weighs its own stake again, with no proposal. R273: the welcome withholds its privileges below the
// required stake of the moment (stake.go::welcomeWithheldFor), so a miner of 1 DNDR keeps the entry weight up to
// ramp_start_time and weighs its own stake from the ramp on, before end_time.
func TestStakeOpenPhaseEndsByItself(t *testing.T) {
	f := initFixture(t)
	p, err := f.keeper.Params.Get(f.ctx)
	require.NoError(t, err)
	p.MinStake = 30 * dndr
	p.OpenPhase = &types.OpenPhaseParams{Enabled: true, EntryStakeUdndr: 0, RampStartTime: 1000, RampEndTime: 2000, EndTime: 3000}
	keeper.RequireValidButForTheMode(t, p)
	require.NoError(t, f.keeper.Params.Set(f.ctx, p))
	m, _ := stakeMiner(t, f, 1, 1*dndr)
	at(f, 4, 1000)
	require.Equal(t, 5*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), "at the required stake of the moment during the phase: the entry weight")
	at(f, 5, 2999)
	require.Equal(t, 1*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), "below the required stake of the moment: its own stake")
	at(f, 6, 3000)
	require.Equal(t, 1*dndr, f.keeper.DrawWeightForTest(f.ctx, m.MinerId, m, p), "after end_time: its own stake")
}
