package keeper_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cosmossdk.io/core/address"
	"cosmossdk.io/math"
	addresscodec "github.com/cosmos/cosmos-sdk/codec/address"
	"github.com/cosmos/cosmos-sdk/runtime"
	storetypes "github.com/cosmos/cosmos-sdk/store/v2/types"
	"github.com/cosmos/cosmos-sdk/testutil"
	sdk "github.com/cosmos/cosmos-sdk/types"
	moduletestutil "github.com/cosmos/cosmos-sdk/types/module/testutil"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/keeper"
	module "github.com/DendraNetwork/dendra-network/chain/x/emission/module"
	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// The doubles below keep their balances in the context's store, under a prefix the module never
// uses, so that a cache context that is not written really undoes a transfer, as it does on a chain.

const dndr = uint64(1_000_000)

type storeBank struct {
	key     *storetypes.KVStoreKey
	supply  uint64
	refuse  map[string]bool // recipients whose transfers fail
	failMod bool            // module-to-module transfers fail
}

func (b *storeBank) bal(ctx context.Context, a sdk.AccAddress) uint64 {
	v := sdk.UnwrapSDKContext(ctx).KVStore(b.key).Get(append([]byte("zz_bank/"), a...))
	if v == nil {
		return 0
	}
	return binary.BigEndian.Uint64(v)
}

func (b *storeBank) setBal(ctx context.Context, a sdk.AccAddress, n uint64) {
	v := make([]byte, 8)
	binary.BigEndian.PutUint64(v, n)
	sdk.UnwrapSDKContext(ctx).KVStore(b.key).Set(append([]byte("zz_bank/"), a...), v)
}

func (b *storeBank) move(ctx context.Context, from, to sdk.AccAddress, amt sdk.Coins) error {
	n := amt.AmountOf("udndr").Uint64()
	if have := b.bal(ctx, from); have < n {
		return fmt.Errorf("insufficient funds: %d < %d", have, n)
	}
	b.setBal(ctx, from, b.bal(ctx, from)-n)
	b.setBal(ctx, to, b.bal(ctx, to)+n)
	return nil
}

func (b *storeBank) SpendableCoins(ctx context.Context, a sdk.AccAddress) sdk.Coins {
	n := b.bal(ctx, a)
	if n == 0 {
		return nil
	}
	return sdk.NewCoins(sdk.NewCoin("udndr", math.NewIntFromUint64(n)))
}

func (b *storeBank) GetSupply(_ context.Context, denom string) sdk.Coin {
	return sdk.NewCoin(denom, math.NewIntFromUint64(b.supply))
}

func (b *storeBank) SendCoinsFromModuleToModule(ctx context.Context, from, to string, amt sdk.Coins) error {
	if b.failMod {
		return errors.New("module transfer refused")
	}
	return b.move(ctx, authtypes.NewModuleAddress(from), authtypes.NewModuleAddress(to), amt)
}

func (b *storeBank) SendCoinsFromModuleToAccount(ctx context.Context, from string, to sdk.AccAddress, amt sdk.Coins) error {
	if b.refuse[string(to)] {
		return errors.New("recipient refused")
	}
	return b.move(ctx, authtypes.NewModuleAddress(from), to, amt)
}

type fakeStaking struct {
	vals  []stakingtypes.Validator
	byVal map[string][]stakingtypes.Delegation // by operator address, in delegation order
	fail  bool
}

func (s *fakeStaking) GetBondedValidatorsByPower(context.Context) ([]stakingtypes.Validator, error) {
	if s.fail {
		return nil, errors.New("staking unreadable")
	}
	return s.vals, nil
}

func (s *fakeStaking) GetValidatorDelegations(_ context.Context, v sdk.ValAddress) ([]stakingtypes.Delegation, error) {
	return s.byVal[v.String()], nil
}

func (s *fakeStaking) GetDelegation(_ context.Context, d sdk.AccAddress, v sdk.ValAddress) (stakingtypes.Delegation, error) {
	for _, del := range s.byVal[v.String()] {
		if del.DelegatorAddress == d.String() {
			return del, nil
		}
	}
	return stakingtypes.Delegation{}, stakingtypes.ErrNoDelegation
}

func (s *fakeStaking) GetAllValidators(context.Context) ([]stakingtypes.Validator, error) {
	return s.vals, nil
}

func (s *fakeStaking) ValidatorAddressCodec() address.Codec {
	return addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32ValidatorAddrPrefix())
}

func (s *fakeStaking) delegate(del sdk.AccAddress, val int, tokens uint64) {
	v := &s.vals[val]
	sh := math.LegacyNewDecFromInt(math.NewIntFromUint64(tokens))
	v.Tokens = v.Tokens.Add(math.NewIntFromUint64(tokens))
	v.DelegatorShares = v.DelegatorShares.Add(sh)
	s.byVal[v.OperatorAddress] = append(s.byVal[v.OperatorAddress], stakingtypes.Delegation{
		DelegatorAddress: del.String(), ValidatorAddress: v.OperatorAddress, Shares: sh,
	})
}

// paidOut is every coin the doubles hold outside the emission module account.
func (b *storeBank) paidOut(ctx context.Context, mod sdk.AccAddress) uint64 {
	var n uint64
	it := sdk.UnwrapSDKContext(ctx).KVStore(b.key).Iterator([]byte("zz_bank/"), []byte("zz_bank0"))
	defer it.Close()
	for ; it.Valid(); it.Next() {
		if string(it.Key()[len("zz_bank/"):]) != string(mod) {
			n += binary.BigEndian.Uint64(it.Value())
		}
	}
	return n
}

type fakeSource struct {
	claims   []types.GPUPresence
	err      error
	from, to uint64
	calls    int
	// asSent keeps each claim's PassedPpm as written; otherwise a claim written without one earned its
	// whole epoch, as every claim of these benches did before R169.
	asSent   bool
	epochErr error
	checked  []uint64
}

func (s *fakeSource) GPUPresence(_ context.Context, from, to uint64) ([]types.GPUPresence, error) {
	s.from, s.to = from, to
	s.calls++
	out := append([]types.GPUPresence{}, s.claims...)
	for i := range out {
		if !s.asSent && out[i].PassedPpm == 0 {
			out[i].PassedPpm = types.FullPresencePpm
		}
	}
	return out, s.err
}

func (s *fakeSource) CheckEpochBlocks(_ context.Context, epochBlocks uint64) error {
	s.checked = append(s.checked, epochBlocks)
	return s.epochErr
}

// fakeWithdraw answers x/distribution's withdraw address: the delegator itself unless one is set, and
// an error for a delegator listed in fail (with the delegator's own address, as the SDK returns it).
type fakeWithdraw struct {
	to   map[string]sdk.AccAddress
	fail map[string]bool
}

func (w *fakeWithdraw) GetDelegatorWithdrawAddr(_ context.Context, d sdk.AccAddress) (sdk.AccAddress, error) {
	if w.fail[string(d)] {
		return d, errors.New("distribution store unreadable")
	}
	if a, ok := w.to[string(d)]; ok {
		return a, nil
	}
	return d, nil
}

// fakePayee pays each miner at itself unless a payout address is listed for it.
type fakePayee struct {
	to   map[string]sdk.AccAddress
	fail map[string]bool
}

func (p *fakePayee) PayeeOf(_ context.Context, m sdk.AccAddress) (sdk.AccAddress, error) {
	if p.fail[string(m)] {
		return nil, errors.New("miner unreadable")
	}
	if a, ok := p.to[string(m)]; ok {
		return a, nil
	}
	return m, nil
}

type presenceFixture struct {
	ctx     sdk.Context
	k       keeper.Keeper
	bank    *storeBank
	staking *fakeStaking
	src     *fakeSource
	payee   *fakePayee
	wd      *fakeWithdraw
	mod     sdk.AccAddress
}

func claim(a sdk.AccAddress, stake uint64) types.GPUPresence {
	return types.GPUPresence{Address: a, OwnStake: stake}
}

func acct(s string) sdk.AccAddress { return sdk.AccAddress([]byte(fmt.Sprintf("%-20s", s))) }

// launchPresence is the economy of the mainnet with an epoch of 10 blocks and a year of 360 epochs
// (90 per period, 4 periods): 0.30 DNDR per epoch for 500 DNDR of own stake, 2 % per year for bonded
// stake, 10 % decay per period, brake at 5 % of the Reserve per year, cap at 10 % per year.
func launchPresence() types.Params {
	p := types.DefaultParams()
	p.EpochBlocks = 10
	p.Model = types.EmissionModel_EMISSION_MODEL_PRESENCE
	p.Presence = &types.PresenceParams{
		GpuEnabled: true, GpuRatePerEpoch: 300_000, GpuStakeCap: 500 * dndr,
		DelegatorEnabled: true, DelegatorRateBpsPerYear: 200,
		DecayEnabled: true, PeriodEpochs: 90, PeriodsPerYear: 4, DecayBps: 1000,
		BrakeEnabled: true, BrakeThresholdBps: 500, BrakeDecayBps: 2000,
		OutflowCapBpsPerYear: 1000,
		SweepEnabled:         true,
	}
	return p
}

func newPresenceFixture(t *testing.T, p types.Params, reserve uint64) *presenceFixture {
	t.Helper()
	enc := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("presence")).Ctx
	bank := &storeBank{key: key, supply: 10_000_000 * dndr, refuse: map[string]bool{}}
	addr := addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix())
	k := keeper.NewKeeper(runtime.NewKVStoreService(key), enc.Codec, addr, authtypes.NewModuleAddress(types.GovModuleName), bank)
	f := &presenceFixture{ctx: ctx.WithEventManager(sdk.NewEventManager()), k: k, bank: bank,
		staking: &fakeStaking{byVal: map[string][]stakingtypes.Delegation{}},
		src:     &fakeSource{}, payee: &fakePayee{to: map[string]sdk.AccAddress{}, fail: map[string]bool{}},
		wd:  &fakeWithdraw{to: map[string]sdk.AccAddress{}, fail: map[string]bool{}},
		mod: authtypes.NewModuleAddress(types.ModuleName)}
	k.SetStakingKeeper(f.staking)
	k.SetDistributionKeeper(f.wd)
	k.SetPresenceSource(f.src)
	k.SetPayeeResolver(f.payee)
	bank.setBal(f.ctx, f.mod, reserve)
	require.NoError(t, p.Validate())
	require.NoError(t, k.InitGenesis(f.ctx, types.GenesisState{Params: p, State: &types.EmissionState{Reserve: reserve, LastSupply: bank.supply}}))
	return f
}

func (f *presenceFixture) addValidator(name string) int {
	op := sdk.ValAddress([]byte(fmt.Sprintf("%-20s", name))).String()
	f.staking.vals = append(f.staking.vals, stakingtypes.Validator{
		OperatorAddress: op, Status: stakingtypes.Bonded,
		Tokens: math.ZeroInt(), DelegatorShares: math.LegacyZeroDec(),
		Commission: stakingtypes.NewCommission(math.LegacyZeroDec(), math.LegacyOneDec(), math.LegacyOneDec()),
	})
	return len(f.staking.vals) - 1
}

// epoch runs RunEpoch at the next epoch height and returns the presence event's attributes.
func (f *presenceFixture) epoch(t *testing.T) map[string]string {
	t.Helper()
	last, _ := f.k.LastEpoch.Get(f.ctx)
	p, err := f.k.Params.Get(f.ctx)
	require.NoError(t, err)
	f.ctx = f.ctx.WithBlockHeight(int64(last + p.EpochBlocks)).WithEventManager(sdk.NewEventManager())
	require.NoError(t, f.k.RunEpoch(f.ctx))
	for _, ev := range f.ctx.EventManager().Events() {
		if ev.Type == "emission_presence_epoch" || ev.Type == "emission_epoch_deferred" {
			out := map[string]string{"type": ev.Type}
			for _, a := range ev.Attributes {
				out[a.Key] = a.Value
			}
			return out
		}
	}
	t.Fatalf("no emission event at height %d", f.ctx.BlockHeight())
	return nil
}

func (f *presenceFixture) reserve(t *testing.T) uint64 {
	t.Helper()
	v, err := f.k.Reserve.Get(f.ctx)
	require.NoError(t, err)
	return v
}

func (f *presenceFixture) state(t *testing.T) types.PresenceState {
	t.Helper()
	st, err := f.k.Presence.Get(f.ctx)
	require.NoError(t, err)
	return st
}

// The identity the module lives by, with equality: the sweep leaves no unclaimed coin behind.
func (f *presenceFixture) requireBacked(t *testing.T) {
	t.Helper()
	w, _ := f.k.WorkPool.Get(f.ctx)
	a, _ := f.k.AvailPool.Get(f.ctx)
	require.Equal(t, f.bank.bal(f.ctx, f.mod), f.reserve(t)+w+a, "balance(emission) == Reserve + WorkPool + AvailPool")
}

func TestPresenceGPURateScalesWithOwnStakeUpToTheCap(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	a, b, c, d := acct("gpu-a"), acct("gpu-b"), acct("gpu-c"), acct("gpu-d")
	f.src.claims = []types.GPUPresence{claim(a, 0), claim(b, 250*dndr), claim(c, 500*dndr), claim(d, 5000*dndr)}
	before := f.reserve(t)
	ev := f.epoch(t)
	require.Equal(t, "paid", ev["gpu"])
	require.Equal(t, "false", ev["prorata"])
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, a), "no own stake, no presence")
	require.Equal(t, uint64(150_000), f.bank.bal(f.ctx, b), "half the cap, half the rate")
	require.Equal(t, uint64(300_000), f.bank.bal(f.ctx, c), "0.30 DNDR for 500 DNDR")
	require.Equal(t, uint64(300_000), f.bank.bal(f.ctx, d), "stake above the cap earns the full rate, no more")
	require.Equal(t, before-750_000, f.reserve(t))
	require.Equal(t, uint64(750_000), f.state(t).GpuPaidTotal)
	f.requireBacked(t)
	require.Equal(t, uint64(0), f.src.from, "the first window starts at height 0")
	require.Equal(t, uint64(10), f.src.to)
	f.epoch(t)
	require.Equal(t, uint64(10), f.src.from, "the window is (last epoch, this epoch]")
	require.Equal(t, uint64(20), f.src.to)
}

func TestPresenceDelegatorsEarnAStraightLineOnBondedStake(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	v := f.addValidator("val-1")
	small, big := acct("delegator"), acct("big")
	f.staking.delegate(small, v, 1000*dndr)
	f.staking.delegate(big, v, 1_000_000*dndr)
	ev := f.epoch(t)
	// Each delegation earns 2 % of its own tokens over the 360 epochs of a year, rounded down once.
	require.Equal(t, uint64(55_555), f.bank.bal(f.ctx, small))
	require.Equal(t, uint64(55_555_555), f.bank.bal(f.ctx, big))
	require.Equal(t, "55611110", ev["delegator_paid"])
	f.requireBacked(t)

	// With a commission of 10 %, the operator takes it on every delegation, its own included.
	g := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	w := g.addValidator("val-2")
	g.staking.vals[w].Commission = stakingtypes.NewCommission(math.LegacyNewDecWithPrec(1, 1), math.LegacyOneDec(), math.LegacyOneDec())
	g.staking.delegate(small, w, 3600*dndr)
	g.epoch(t)
	operator := sdk.AccAddress(acct("val-2"))
	require.Equal(t, uint64(180_000), g.bank.bal(g.ctx, small), "200 000 owed, less 10 %")
	require.Equal(t, uint64(20_000), g.bank.bal(g.ctx, operator))
}

func TestPresenceProjectPocketsEarnNothing(t *testing.T) {
	p := launchPresence()
	pocket := acct("project-validator")
	p.ProjectAddresses = []string{pocket.String()}
	f := newPresenceFixture(t, p, 3_000_000*dndr)
	v := f.addValidator("project-validator") // its operator account is the pocket
	f.staking.vals[v].Commission = stakingtypes.NewCommission(math.LegacyNewDecWithPrec(5, 2), math.LegacyOneDec(), math.LegacyOneDec())
	f.staking.delegate(pocket, v, 600_000*dndr)
	f.src.claims = []types.GPUPresence{claim(pocket, 500*dndr)}
	ev := f.epoch(t)
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, pocket), "a project pocket earns no GPU presence and nothing on its own stake")
	require.Equal(t, "0", ev["owed"])

	// An outside delegator on the project's validator earns on its own stake, less the commission;
	// the commission of a project operator is not paid, it stays in the Reserve.
	outsider := acct("outsider")
	f.staking.delegate(outsider, v, 3600*dndr)
	before := f.reserve(t)
	f.epoch(t)
	require.Equal(t, uint64(190_000), f.bank.bal(f.ctx, outsider))
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, pocket))
	require.Equal(t, before-190_000, f.reserve(t))
	f.requireBacked(t)
}

// After a slash a share is worth a fraction of a token, and a delegation's tokens are rounded down
// before the rate applies: 215 999 tokens for 2 shares make one share 107 999.5 tokens, which earns
// 5 udndr at 2 % over 360 epochs (107 999 / 18 000), not the 6 that 108 000 would.
func TestPresenceFractionalSharesRoundAgainstThePayout(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	v := f.addValidator("val-slashed")
	d := acct("delegator")
	f.staking.vals[v].Tokens = math.NewInt(215_999)
	f.staking.vals[v].DelegatorShares = math.LegacyNewDec(2)
	op := f.staking.vals[v].OperatorAddress
	f.staking.byVal[op] = []stakingtypes.Delegation{
		{DelegatorAddress: d.String(), ValidatorAddress: op, Shares: math.LegacyOneDec()},
		{DelegatorAddress: acct("other").String(), ValidatorAddress: op, Shares: math.LegacyOneDec()},
	}
	f.epoch(t)
	require.Equal(t, uint64(5), f.bank.bal(f.ctx, d))
}

func TestPresenceSelectedByGovernanceStartsAtTheLaunchRates(t *testing.T) {
	p := launchPresence()
	p.Model = types.EmissionModel_EMISSION_MODEL_RESERVE_SPLIT
	f := newPresenceFixture(t, p, 3_000_000*dndr)
	_, err := f.k.Presence.Get(f.ctx)
	require.Error(t, err)
	p.Model = types.EmissionModel_EMISSION_MODEL_PRESENCE
	require.NoError(t, f.k.Params.Set(f.ctx, p))
	f.src.claims = []types.GPUPresence{claim(acct("g"), 500*dndr)}
	ev := f.epoch(t)
	require.Equal(t, "1000000", ev["factor_ppm"])
	require.Equal(t, uint64(300_000), f.bank.bal(f.ctx, acct("g")))
	require.Equal(t, uint64(1_000_000), f.state(t).FactorPpm)
}

// The presence model keeps the supply counter moving, so the burns of each epoch are reported.
func TestPresenceReportsTheDemandOfEachEpoch(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	f.bank.supply -= 7 * dndr
	require.Equal(t, fmt.Sprint(7*dndr), f.epoch(t)["demand"])
	f.bank.supply -= 2 * dndr
	require.Equal(t, fmt.Sprint(2*dndr), f.epoch(t)["demand"], "measured from the previous epoch, not from genesis")
	got, err := f.k.LastSupply.Get(f.ctx)
	require.NoError(t, err)
	require.Equal(t, f.bank.supply, got)
}

func TestPresenceOneRatePerIdentity(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	v := f.addValidator("val-1")
	miner := acct("miner-and-delegator")
	f.staking.delegate(miner, v, 100_000*dndr)
	// The source repeats the miner: one identity is paid once, at one full rate at most.
	f.src.claims = []types.GPUPresence{claim(miner, 100*dndr), claim(miner, 900*dndr), claim(miner, 10*dndr)}
	other := acct("plain-delegator")
	f.staking.delegate(other, v, 3600*dndr)
	f.epoch(t)
	require.Equal(t, uint64(300_000), f.bank.bal(f.ctx, miner), "an identity paid as a GPU earns no delegator presence on top")
	require.Equal(t, uint64(200_000), f.bank.bal(f.ctx, other), "and takes nothing of what the others are owed")
}

func TestPresenceSharesTheSingleCapProRata(t *testing.T) {
	// A Reserve of 1000 DNDR: the cap of one epoch is 1000 x 10 % / 360 = 0.2777 DNDR, below what
	// three full GPUs and a delegator are owed.
	f := newPresenceFixture(t, launchPresence(), 1000*dndr)
	v := f.addValidator("val-1")
	f.staking.delegate(acct("delegator"), v, 360_000*dndr)
	g1, g2, g3 := acct("g1"), acct("g2"), acct("g3")
	f.src.claims = []types.GPUPresence{claim(g1, 500*dndr), claim(g2, 500*dndr), claim(g3, 250*dndr)}
	ev := f.epoch(t)
	require.Equal(t, "true", ev["prorata"])
	budget := 1000 * dndr * 1000 / (10000 * 360)
	owed := uint64(300_000 + 300_000 + 150_000 + 360_000*dndr*200/(10000*360))
	require.Equal(t, fmt.Sprint(budget), ev["cap"])
	require.Equal(t, fmt.Sprint(owed), ev["owed"])
	require.Equal(t, uint64(300_000)*budget/owed, f.bank.bal(f.ctx, g1))
	require.Equal(t, uint64(150_000)*budget/owed, f.bank.bal(f.ctx, g3), "the same fraction for every amount")
	paid := f.bank.paidOut(f.ctx, f.mod)
	require.LessOrEqual(t, paid, budget, "never more than the cap")
	require.Equal(t, 1000*dndr-paid, f.reserve(t), "the rounding and the excess stay in the Reserve")
	f.requireBacked(t)
}

func TestPresenceDecaysEachPeriodAndBrakes(t *testing.T) {
	p := launchPresence()
	p.Presence.PeriodEpochs = 2
	p.Presence.BrakeEnabled = false
	f := newPresenceFixture(t, p, 3_000_000*dndr)
	f.src.claims = []types.GPUPresence{claim(acct("g"), 500*dndr)}
	ev := f.epoch(t)
	require.Equal(t, "false", ev["period_closed"])
	require.Equal(t, uint64(1_000_000), f.state(t).FactorPpm)
	ev = f.epoch(t)
	require.Equal(t, "true", ev["period_closed"])
	require.Equal(t, uint64(900_000), f.state(t).FactorPpm, "10 % per period")
	f.epoch(t)
	require.Equal(t, uint64(270_000), f.bank.bal(f.ctx, acct("g"))-600_000, "the next epoch pays the decayed rate")
	f.epoch(t)
	require.Equal(t, uint64(810_000), f.state(t).FactorPpm)
	require.Equal(t, []uint64{600_000, 540_000}, f.state(t).PastPeriodOutflows)

	// No floor at launch: the factor keeps falling.
	for i := 0; i < 400; i++ {
		f.epoch(t)
	}
	require.Equal(t, uint64(0), f.state(t).FactorPpm, "with floor_ppm = 0 nothing holds the rate up")

	// The brake: with a threshold the trailing year exceeds, the period decays by 20 %.
	p.Presence.BrakeEnabled = true
	// 1000 DNDR, a cap of the whole Reserve per year (8 epochs): 0.30 DNDR per epoch is paid in
	// full, and two epochs pay 0.6 DNDR, above 0.01 % of the Reserve.
	p.Presence.BrakeThresholdBps = 1
	p.Presence.OutflowCapBpsPerYear = 10000
	g := newPresenceFixture(t, p, 1000*dndr)
	g.src.claims = []types.GPUPresence{claim(acct("g"), 500*dndr)}
	g.epoch(t)
	ev = g.epoch(t)
	require.Equal(t, "true", ev["braked"])
	require.Equal(t, uint64(800_000), g.state(t).FactorPpm)

	// A floor stops the decay.
	p.Presence.BrakeEnabled = false
	p.Presence.FloorPpm = 850_000
	h := newPresenceFixture(t, p, 3_000_000*dndr)
	for i := 0; i < 8; i++ {
		h.epoch(t)
	}
	require.Equal(t, uint64(850_000), h.state(t).FactorPpm)
}

func TestPresenceBrakeReadsTheTrailingYear(t *testing.T) {
	p := launchPresence()
	p.Presence.PeriodEpochs = 1
	p.Presence.PeriodsPerYear = 3
	p.Presence.OutflowCapBpsPerYear = 10000
	// 0.6 DNDR per epoch on a Reserve of 6000 DNDR: the threshold of 3 bps is 1.8 DNDR of the Reserve
	// left, which three epochs of outflow exceed and two do not.
	p.Presence.BrakeThresholdBps = 3
	p.Presence.DecayBps = 0 // no ordinary decay: the outflow stays at 0.6 DNDR per epoch until the brake
	f := newPresenceFixture(t, p, 6000*dndr)
	f.src.claims = []types.GPUPresence{claim(acct("g1"), 500*dndr), claim(acct("g2"), 500*dndr)}
	require.Equal(t, "false", f.epoch(t)["braked"])
	require.Equal(t, "false", f.epoch(t)["braked"])
	require.Equal(t, "true", f.epoch(t)["braked"], "three periods of outflow reach the threshold")
	require.Len(t, f.state(t).PastPeriodOutflows, 2, "the trailing year keeps periods_per_year - 1 closed periods")
}

// A vote that shortens the year leaves more closed periods in the state than the year now holds. The
// brake reads only the newest ones: an old period of heavy outflow that the year no longer holds does
// not trip it.
func TestPresenceBrakeReadsOnlyTheYearItHolds(t *testing.T) {
	p := launchPresence()
	p.Presence.PeriodEpochs = 1
	p.Presence.PeriodsPerYear = 4
	f := newPresenceFixture(t, p, 3_000_000*dndr)
	carried := types.PresenceState{FactorPpm: types.FactorOne, PastPeriodOutflows: []uint64{2_000_000 * dndr, 0, 0, 0, 0}}
	require.NoError(t, f.k.Presence.Set(f.ctx, carried))
	ev := f.epoch(t)
	require.Equal(t, "true", ev["period_closed"])
	require.Equal(t, "false", ev["braked"], "the period of heavy outflow is older than the year")
	require.Equal(t, []uint64{0, 0, 0}, f.state(t).PastPeriodOutflows, "the roll keeps periods_per_year - 1 periods")
}

func TestPresenceEveryMechanismHasItsSwitch(t *testing.T) {
	run := func(mut func(*types.PresenceParams)) (*presenceFixture, map[string]string) {
		p := launchPresence()
		p.Presence.PeriodEpochs = 1
		mut(p.Presence)
		f := newPresenceFixture(t, p, 3_000_000*dndr)
		v := f.addValidator("v")
		f.staking.delegate(acct("d"), v, 360_000*dndr)
		f.src.claims = []types.GPUPresence{claim(acct("g"), 500*dndr)}
		f.bank.setBal(f.ctx, f.mod, f.bank.bal(f.ctx, f.mod)+777) // a surplus to sweep
		return f, f.epoch(t)
	}
	f, ev := run(func(pp *types.PresenceParams) { pp.GpuEnabled = false })
	require.Equal(t, "off", ev["gpu"])
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, acct("g")))
	require.Equal(t, 0, f.src.calls, "a switched-off role does not even ask its source")

	f, ev = run(func(pp *types.PresenceParams) { pp.DelegatorEnabled = false })
	require.Equal(t, "off", ev["delegator"])
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, acct("d")))

	f, ev = run(func(pp *types.PresenceParams) { pp.DecayEnabled = false; pp.BrakeThresholdBps = 0 })
	require.Equal(t, uint64(1_000_000), f.state(t).FactorPpm)
	require.Equal(t, "false", ev["braked"], "the brake acts through the decay: with the decay off it is not reported")

	f, ev = run(func(pp *types.PresenceParams) { pp.SweepEnabled = false })
	require.Equal(t, "0", ev["swept"])
	w, _ := f.k.WorkPool.Get(f.ctx)
	require.Equal(t, f.bank.bal(f.ctx, f.mod), f.reserve(t)+w+777, "the surplus stays outside the Reserve")

	f, ev = run(func(pp *types.PresenceParams) {})
	require.Equal(t, "777", ev["swept"])
	f.requireBacked(t)

	_, ev = run(func(pp *types.PresenceParams) { pp.OutflowCapBpsPerYear = 0 })
	require.Equal(t, "0", ev["gpu_paid"], "a cap of zero pays nothing")
	require.Equal(t, "0", ev["delegator_paid"])
}

func TestPresenceRefusedTransfersStayInTheReserve(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	v := f.addValidator("v")
	f.staking.delegate(acct("d"), v, 360_000*dndr)
	ok, ko := acct("ok"), acct("refused")
	f.bank.refuse[string(ko)] = true
	f.bank.refuse[string(acct("d"))] = true
	f.src.claims = []types.GPUPresence{claim(ok, 500*dndr), claim(ko, 500*dndr)}
	before := f.reserve(t)
	ev := f.epoch(t)
	require.Equal(t, "transfer_failed", ev["gpu"])
	require.Equal(t, "transfer_failed", ev["delegator"])
	require.Equal(t, uint64(300_000), f.bank.bal(f.ctx, ok))
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, acct("d")))
	require.Equal(t, before-300_000, f.reserve(t), "what was refused stays in the Reserve")
	require.Equal(t, uint64(300_000), f.bank.paidOut(f.ctx, f.mod))
	f.requireBacked(t)
}

func TestPresenceUnwiredSourcesSaySo(t *testing.T) {
	enc := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("unwired")).Ctx.WithEventManager(sdk.NewEventManager())
	bank := &storeBank{key: key, supply: 1}
	k := keeper.NewKeeper(runtime.NewKVStoreService(key), enc.Codec, addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		authtypes.NewModuleAddress(types.GovModuleName), bank)
	bank.setBal(ctx, authtypes.NewModuleAddress(types.ModuleName), 1000*dndr)
	require.NoError(t, k.InitGenesis(ctx, types.GenesisState{Params: launchPresence(), State: &types.EmissionState{Reserve: 1000 * dndr, LastSupply: 1}}))
	ctx = ctx.WithBlockHeight(10)
	require.NoError(t, k.RunEpoch(ctx))
	var ev sdk.Event
	for _, e := range ctx.EventManager().Events() {
		if e.Type == "emission_presence_epoch" {
			ev = e
		}
	}
	got := map[string]string{}
	for _, a := range ev.Attributes {
		got[a.Key] = a.Value
	}
	require.Equal(t, "no_source", got["gpu"])
	require.Equal(t, "no_source", got["delegator"])

	f := newPresenceFixture(t, launchPresence(), 1000*dndr)
	f.src.err = errors.New("jobs unreadable")
	f.staking.fail = true
	ev2 := f.epoch(t)
	require.Equal(t, "source_failed", ev2["gpu"])
	require.Equal(t, "source_failed", ev2["delegator"])
}

func TestPresenceDeferralLeavesEverythingAsItWas(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 1000*dndr)
	f.src.claims = []types.GPUPresence{claim(acct("g"), 500*dndr)}
	f.epoch(t)
	stBefore := f.state(t)
	f.bank.setBal(f.ctx, f.mod, f.reserve(t)-1) // the account no longer backs the Reserve
	ev := f.epoch(t)
	require.Equal(t, "emission_epoch_deferred", ev["type"])
	require.Equal(t, "module_account_cannot_back_accounting", ev["reason"])
	require.Equal(t, stBefore, f.state(t), "a deferred epoch does not count towards the decay period")
	require.Equal(t, uint64(1000*dndr*1000/(10000*360)), f.bank.bal(f.ctx, acct("g")), "only the first epoch paid")
}

// The model switch: params that select the reserve split model never reach the presence code, and
// params of the presence model never take the reserve split path (no security tranche, no pool).
func TestPresenceModelIgnoresTheReserveSplitFields(t *testing.T) {
	p := launchPresence()
	p.ReserveReleaseBps, p.WorkSplitBps, p.AvailSplitBps = 10000, 5000, 2000
	f := newPresenceFixture(t, p, 1000*dndr)
	f.epoch(t)
	w, _ := f.k.WorkPool.Get(f.ctx)
	a, _ := f.k.AvailPool.Get(f.ctx)
	s, _ := f.k.SecurityDistributedTotal.Get(f.ctx)
	require.Zero(t, w+a+s)
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, authtypes.NewModuleAddress(authtypes.FeeCollectorName)))

	p.Model = types.EmissionModel_EMISSION_MODEL_RESERVE_SPLIT
	g := newPresenceFixture(t, p, 1000*dndr)
	g.src.claims = []types.GPUPresence{claim(acct("g"), 500*dndr)}
	ev := g.ctx.WithBlockHeight(10).WithEventManager(sdk.NewEventManager())
	require.NoError(t, g.k.RunEpoch(ev))
	require.Equal(t, 0, g.src.calls)
	_, err := g.k.Presence.Get(g.ctx)
	require.Error(t, err, "the reserve split model writes no presence state")
}

// Over many epochs, with random claims, delegations, refusals and coins withdrawn to the module, the
// identity holds with equality and every coin is accounted for.
func TestPresenceAccountingOverManyEpochs(t *testing.T) {
	for _, seed := range []int64{1, 7, 2026} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			p := launchPresence()
			p.Presence.PeriodEpochs = 3
			f := newPresenceFixture(t, p, 3_000_000*dndr)
			for i := 0; i < 4; i++ {
				f.addValidator(fmt.Sprint("v", i))
			}
			start := f.reserve(t)
			var paidOut, sweptIn uint64
			for e := 0; e < 300; e++ {
				if r.Intn(4) == 0 {
					f.staking.delegate(acct(fmt.Sprint("d", r.Intn(30))), r.Intn(4), uint64(r.Intn(50_000))*dndr)
				}
				f.src.claims = nil
				for i := 0; i < r.Intn(40); i++ {
					f.src.claims = append(f.src.claims, types.GPUPresence{Address: acct(fmt.Sprint("g", r.Intn(60))), OwnStake: uint64(r.Intn(900)) * dndr})
				}
				f.bank.refuse = map[string]bool{string(acct(fmt.Sprint("g", r.Intn(60)))): true}
				if r.Intn(10) == 0 {
					f.bank.refuse[string(acct(fmt.Sprint("d", r.Intn(30))))] = true
				}
				if r.Intn(5) == 0 {
					in := uint64(r.Intn(1_000_000))
					f.bank.setBal(f.ctx, f.mod, f.bank.bal(f.ctx, f.mod)+in) // rewards withdrawn to the module
				}
				ev := f.epoch(t)
				var gp, dp, sw uint64
				fmt.Sscan(ev["gpu_paid"], &gp)
				fmt.Sscan(ev["delegator_paid"], &dp)
				fmt.Sscan(ev["swept"], &sw)
				var budget uint64
				fmt.Sscan(ev["cap"], &budget)
				require.LessOrEqual(t, gp+dp, budget)
				paidOut += gp + dp
				sweptIn += sw
				f.requireBacked(t)
			}
			st := f.state(t)
			require.Equal(t, start+sweptIn-paidOut, f.reserve(t))
			require.Equal(t, paidOut, st.GpuPaidTotal+st.DelegatorPaidTotal)
			require.Equal(t, sweptIn, st.SweptTotal)
			require.Equal(t, paidOut, f.bank.paidOut(f.ctx, f.mod), "every coin that left is in an account")
			t.Logf("seed=%d epochs=300 paid=%d swept=%d factor=%d", seed, paidOut, sweptIn, st.FactorPpm)
		})
	}
}

// The same epoch, with the source's list in another order, writes the same bytes and emits the same
// event: nothing that writes state depends on the order of a list or of a map.
func TestPresenceIsIndependentOfTheSourceOrder(t *testing.T) {
	snapshot := func(order []int) (string, string) {
		f := newPresenceFixture(t, launchPresence(), 1000*dndr) // prorata on
		v := f.addValidator("v")
		f.staking.delegate(acct("d"), v, 360_000*dndr)
		base := []types.GPUPresence{claim(acct("a"), 100*dndr), claim(acct("b"), 500*dndr), claim(acct("c"), 333*dndr), claim(acct("a"), 400*dndr), claim(acct("e"), 7*dndr)}
		for _, i := range order {
			f.src.claims = append(f.src.claims, base[i])
		}
		ev := f.epoch(t)
		var sb strings.Builder
		it := f.ctx.KVStore(f.bank.key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			fmt.Fprintf(&sb, "%x=%x;", it.Key(), it.Value())
		}
		it.Close()
		return sb.String(), fmt.Sprint(ev)
	}
	s1, e1 := snapshot([]int{0, 1, 2, 3, 4})
	s2, e2 := snapshot([]int{4, 3, 2, 1, 0})
	s3, e3 := snapshot([]int{2, 0, 4, 1, 3})
	require.Equal(t, s1, s2)
	require.Equal(t, s1, s3)
	require.Equal(t, e1, e2)
	require.Equal(t, e1, e3)
}

func TestPresenceQueryReportsTheRateAndCapNow(t *testing.T) {
	p := launchPresence()
	p.Presence.PeriodEpochs = 1
	f := newPresenceFixture(t, p, 3_600_000*dndr)
	q := keeper.NewQueryServerImpl(f.k)
	resp, err := q.Presence(f.ctx, &types.QueryPresenceRequest{})
	require.NoError(t, err)
	require.Nil(t, resp.State, "no presence epoch has run")
	require.Equal(t, uint64(300_000), resp.GpuRatePerEpochNow, "the launch rate")
	require.Equal(t, 3_600_000*dndr*1000/(10000*4), resp.OutflowCapPerEpochNow)
	f.epoch(t)
	resp, err = q.Presence(f.ctx, &types.QueryPresenceRequest{})
	require.NoError(t, err)
	require.Equal(t, uint64(270_000), resp.GpuRatePerEpochNow)
}

// A miner is paid at the account the payee resolver names, never at the identity the source lists;
// a miner whose payee cannot be read is owed nothing and takes no share of the cap; without a
// resolver, GPU presence pays nothing.
func TestPresencePaysTheMinerAtItsPayee(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	miner, payout, broken := acct("miner"), acct("payout-address"), acct("broken")
	f.payee.to[string(miner)] = payout
	f.payee.fail[string(broken)] = true
	f.src.claims = []types.GPUPresence{claim(miner, 500*dndr), claim(broken, 500*dndr)}
	ev := f.epoch(t)
	require.Equal(t, uint64(300_000), f.bank.bal(f.ctx, payout))
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, miner), "never the miner's own identity when it set a payout address")
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, broken))
	require.Equal(t, "payee_failed", ev["gpu"])
	require.Equal(t, "300000", ev["owed"], "an unresolved miner is not owed")

	enc := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("nopayee")).Ctx.WithEventManager(sdk.NewEventManager())
	bank := &storeBank{key: key, supply: 1, refuse: map[string]bool{}}
	k := keeper.NewKeeper(runtime.NewKVStoreService(key), enc.Codec, addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		authtypes.NewModuleAddress(types.GovModuleName), bank)
	src := &fakeSource{claims: []types.GPUPresence{claim(miner, 500*dndr)}}
	k.SetPresenceSource(src)
	bank.setBal(ctx, authtypes.NewModuleAddress(types.ModuleName), 1000*dndr)
	require.NoError(t, k.InitGenesis(ctx, types.GenesisState{Params: launchPresence(), State: &types.EmissionState{Reserve: 1000 * dndr, LastSupply: 1}}))
	ctx = ctx.WithBlockHeight(10)
	require.NoError(t, k.RunEpoch(ctx))
	require.Equal(t, uint64(0), bank.bal(ctx, miner))
	found := false
	for _, e := range ctx.EventManager().Events() {
		for _, a := range e.Attributes {
			if e.Type == "emission_presence_epoch" && a.Key == "gpu" {
				require.Equal(t, "no_payee_resolver", a.Value)
				found = true
			}
		}
	}
	require.True(t, found)
}

// operatorReads lists the lines of Go source that read a miner's operator field. A credit that pays a
// miner must go through the payee resolver; the validators' OperatorAddress is not a miner's.
func operatorReads(src string) []string {
	var out []string
	for i, line := range strings.Split(src, "\n") {
		code := line
		if j := strings.Index(code, "//"); j >= 0 {
			code = code[:j]
		}
		for k := strings.Index(code, ".Operator"); k >= 0; {
			rest := code[k+len(".Operator"):]
			if !strings.HasPrefix(rest, "Address") {
				out = append(out, fmt.Sprintf("%d: %s", i+1, strings.TrimSpace(line)))
				break
			}
			n := strings.Index(rest, ".Operator")
			if n < 0 {
				break
			}
			k += len(".Operator") + n
		}
	}
	return out
}

func TestNoEmissionCreditReadsAMinerOperator(t *testing.T) {
	// The check itself, on a source made for it: it sees a read of .Operator and ignores the
	// validators' OperatorAddress and comments.
	require.Len(t, operatorReads("pay(m.Operator)\nv.OperatorAddress\n// m.Operator in a comment"), 1)
	require.Empty(t, operatorReads("v.OperatorAddress, w.OperatorAddress"))

	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		require.NoError(t, err)
		require.Empty(t, operatorReads(string(src)), "%s reads a miner's operator: pay it through the payee resolver", f)
		checked++
	}
	require.Greater(t, checked, 10, "the keeper sources were read")
}

// Validator and delegator presence goes to the withdraw address the delegator set in x/distribution,
// or to the delegator when it set none; the operator's commission goes to the operator's withdraw
// address. A withdraw address that cannot be read pays nothing: the amount stays in the Reserve, takes
// no share of the cap, and the epoch says so.
func TestPresenceDelegatorPaidAtItsWithdrawAddress(t *testing.T) {
	f := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	v := f.addValidator("val-1")
	f.staking.vals[v].Commission = stakingtypes.NewCommission(math.LegacyNewDecWithPrec(1, 1), math.LegacyOneDec(), math.LegacyOneDec())
	operator := acct("val-1")
	withAddr, plain, broken := acct("with-withdraw"), acct("plain"), acct("broken")
	wallet, opWallet := acct("cold-wallet"), acct("operator-wallet")
	f.wd.to[string(withAddr)] = wallet
	f.wd.to[string(operator)] = opWallet
	f.wd.fail[string(broken)] = true
	for _, d := range []sdk.AccAddress{withAddr, plain, broken} {
		f.staking.delegate(d, v, 3600*dndr) // 200 000 udndr owed each, 20 000 of it commission
	}
	before := f.reserve(t)
	ev := f.epoch(t)
	require.Equal(t, uint64(180_000), f.bank.bal(f.ctx, wallet), "paid at the withdraw address")
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, withAddr), "never at the delegator when it set one")
	require.Equal(t, uint64(180_000), f.bank.bal(f.ctx, plain), "no withdraw address: the delegator itself")
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, broken), "an unreadable withdraw address pays nothing")
	require.Equal(t, uint64(40_000), f.bank.bal(f.ctx, opWallet), "the commission of the two paid delegations")
	require.Equal(t, uint64(0), f.bank.bal(f.ctx, operator))
	require.Equal(t, "payee_failed", ev["delegator"])
	require.Equal(t, "400000", ev["owed"], "what cannot be paid is not owed")
	require.Equal(t, before-400_000, f.reserve(t))
	f.requireBacked(t)

	// An operator whose withdraw address cannot be read: its commission stays in the Reserve.
	g := newPresenceFixture(t, launchPresence(), 3_000_000*dndr)
	w := g.addValidator("val-2")
	g.staking.vals[w].Commission = stakingtypes.NewCommission(math.LegacyNewDecWithPrec(1, 1), math.LegacyOneDec(), math.LegacyOneDec())
	g.wd.fail[string(acct("val-2"))] = true
	g.staking.delegate(plain, w, 3600*dndr)
	ev = g.epoch(t)
	require.Equal(t, uint64(180_000), g.bank.bal(g.ctx, plain))
	require.Equal(t, uint64(0), g.bank.bal(g.ctx, acct("val-2")))
	require.Equal(t, "payee_failed", ev["delegator"])
}

// Without x/distribution wired, delegator presence pays nothing and says so.
func TestPresenceDelegatorWithoutDistributionPaysNothing(t *testing.T) {
	enc := moduletestutil.MakeTestEncodingConfig(module.AppModule{})
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, storetypes.NewTransientStoreKey("nodistr")).Ctx.WithEventManager(sdk.NewEventManager())
	bank := &storeBank{key: key, supply: 1, refuse: map[string]bool{}}
	k := keeper.NewKeeper(runtime.NewKVStoreService(key), enc.Codec, addresscodec.NewBech32Codec(sdk.GetConfig().GetBech32AccountAddrPrefix()),
		authtypes.NewModuleAddress(types.GovModuleName), bank)
	st := &fakeStaking{byVal: map[string][]stakingtypes.Delegation{}}
	k.SetStakingKeeper(st)
	st.vals = append(st.vals, stakingtypes.Validator{OperatorAddress: sdk.ValAddress(acct("v")).String(), Status: stakingtypes.Bonded,
		Tokens: math.ZeroInt(), DelegatorShares: math.LegacyZeroDec(),
		Commission: stakingtypes.NewCommission(math.LegacyZeroDec(), math.LegacyOneDec(), math.LegacyOneDec())})
	st.delegate(acct("d"), 0, 3600*dndr)
	bank.setBal(ctx, authtypes.NewModuleAddress(types.ModuleName), 1000*dndr)
	require.NoError(t, k.InitGenesis(ctx, types.GenesisState{Params: launchPresence(), State: &types.EmissionState{Reserve: 1000 * dndr, LastSupply: 1}}))
	ctx = ctx.WithBlockHeight(10)
	require.NoError(t, k.RunEpoch(ctx))
	require.Equal(t, uint64(0), bank.bal(ctx, acct("d")))
	got := ""
	for _, e := range ctx.EventManager().Events() {
		for _, a := range e.Attributes {
			if e.Type == "emission_presence_epoch" && a.Key == "delegator" {
				got = a.Value
			}
		}
	}
	require.Equal(t, "no_source", got)
}
