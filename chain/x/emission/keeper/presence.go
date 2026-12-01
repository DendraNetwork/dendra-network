// presence.go is the presence model of consensus epoch 16: the Reserve pays presence per role, at a
// rate that decays every period, under a single outflow cap shared pro rata.
//
// One epoch, in order:
//  1. The module account must back Reserve + WorkPool + AvailPool, as in the reserve split model;
//     otherwise the epoch is deferred and nothing moves.
//  2. With the sweep on, whatever the account holds beyond those counters (the staking rewards of the
//     project pockets, withdrawn to this account, or any other transfer to it) joins the Reserve, so
//     the identity balance == Reserve + WorkPool + AvailPool holds with equality again.
//  3. What each role is owed: GPU presence from the source's list (rate x min(own stake, cap) / cap),
//     validator and delegator presence on each delegation to a bonded validator (a straight line per
//     year of epochs), less the validator's commission, which goes to its operator. Delegator presence
//     and commission are paid at the withdraw address x/distribution holds for the account. Project pockets
//     are owed nothing, neither as delegators nor as operators; an identity with a GPU claim earns no
//     delegator presence, so it is paid at one rate, its GPU rate.
//  4. The cap: an epoch pays at most outflow_cap_bps_per_year of the Reserve over the epochs of a
//     year. When more is owed, every amount is scaled by cap / owed; the rest stays in the Reserve.
//  5. Payment, one transfer per recipient in its own cache context: a refused transfer leaves its coins
//     in the Reserve and the counters exactly as if it had not been attempted.
//
// Delegator presence is paid to each delegator directly, never through x/distribution: distribution
// shares an allocation among all the delegators of a validator by stake, so an excluded delegation
// would take its slice of what the others are owed. Paid directly, it is also outside community_tax.
//  6. The period closes after period_epochs epochs: the factor decays by decay_bps, or by
//     brake_decay_bps when the trailing year paid more than brake_threshold_bps of the Reserve.
//
// Determinism: every list that drives a write is a slice in a fixed order (payouts sorted by address
// bytes, validators in x/staking's power order, delegations in x/staking's store order). No map is
// used. All amounts are math.Int: rate x factor
// x stake reaches 10^20 and does not fit in uint64.
//
// A deferred epoch leaves the presence state unchanged, so it does not count towards the decay period.
package keeper

import (
	"bytes"
	"context"
	"errors"
	"sort"
	"strconv"

	"cosmossdk.io/collections"
	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

const (
	deferReasonPresenceStateUnreadable = "presence_state_unreadable"
	deferReasonProjectAddress          = "project_address_unreadable"
)

// Status of each role in the epoch event. "off" is the switch, the others say why nothing or less
// than owed was paid.
const (
	roleOff        = "off"
	rolePaid       = "paid"
	roleNoSource   = "no_source"
	roleSourceFail = "source_failed"
	roleFailed     = "transfer_failed"
	roleNoPayee    = "no_payee_resolver"
	rolePayeeFail  = "payee_failed"
)

// payout is an amount owed to one account. heldMiner names the judge of a held seat pay
// (judge_pay.go::judgesOwed), paid through the judge pay source; it is empty for every other payout.
type payout struct {
	addr      sdk.AccAddress
	amt       math.Int
	heldMiner string
}

// mergePayouts orders payouts by address and adds up those of the same account, so that each
// recipient gets one transfer. A held seat pay merges only with the held seats of the same judge: its
// held part is counted per judge (x/jobs held_pay.go). With no held seat the order and the sums are those
// of the address alone.
func mergePayouts(in []payout) []payout {
	sort.SliceStable(in, func(i, j int) bool {
		if c := bytes.Compare(in[i].addr, in[j].addr); c != 0 {
			return c < 0
		}
		return in[i].heldMiner < in[j].heldMiner
	})
	out := in[:0]
	for _, p := range in {
		if n := len(out); n > 0 && bytes.Equal(out[n-1].addr, p.addr) && out[n-1].heldMiner == p.heldMiner {
			out[n-1].amt = out[n-1].amt.Add(p.amt)
			continue
		}
		out = append(out, p)
	}
	return out
}

// presenceState reads the presence state. A chain that has not run a presence epoch yet, from a
// genesis or after a governance vote that selects the model, has none: its first presence epoch
// starts at the launch rates and writes the state. Nothing writes it earlier, so an export taken
// before that epoch re-imports to the same bytes.
func (k Keeper) presenceState(ctx context.Context) (types.PresenceState, error) {
	st, err := k.Presence.Get(ctx)
	if errors.Is(err, collections.ErrNotFound) {
		return types.PresenceState{FactorPpm: types.FactorOne}, nil
	}
	return st, err
}

// PresenceFactorPpm is the decay factor every presence rate is multiplied by, in millionths of the
// launch rates. The judges' seat complement from the Reserve decays with it.
func (k Keeper) PresenceFactorPpm(ctx context.Context) (uint64, error) {
	st, err := k.presenceState(ctx)
	return st.FactorPpm, err
}

// toPayees replaces each miner of the GPU list by the account it is paid at, before the cap shares
// the budget: a miner whose payee cannot be read is owed nothing this epoch and takes no share of the
// cap. The list stays in the miners' order; two miners paid at one account get two transfers.
func (k Keeper) toPayees(ctx context.Context, h uint64, gpu []payout, status string) ([]payout, string) {
	if len(gpu) == 0 {
		return gpu, status
	}
	r := k.deps.payee
	if r == nil {
		sdk.UnwrapSDKContext(ctx).Logger().Error("emission: GPU presence is owed and no payee resolver is wired, so it pays nothing", "height", h)
		return nil, roleNoPayee
	}
	out := make([]payout, 0, len(gpu))
	for _, g := range gpu {
		payee, err := r.PayeeOf(ctx, g.addr)
		if err != nil || len(payee) == 0 {
			status = rolePayeeFail
			msg := "empty payee"
			if err != nil {
				msg = err.Error()
			}
			sdk.UnwrapSDKContext(ctx).Logger().Error("emission: the payee of a miner cannot be read, its GPU presence stays in the Reserve",
				"height", h, "miner", g.addr.String(), "err", msg)
			continue
		}
		out = append(out, payout{addr: payee, amt: g.amt})
	}
	return out, status
}

// outflowCap is the most one epoch may pay from the Reserve.
func outflowCap(reserve uint64, pp types.PresenceParams) math.Int {
	epy := pp.EpochsPerYear()
	if epy == 0 {
		return math.ZeroInt()
	}
	return math.NewIntFromUint64(reserve).
		Mul(math.NewIntFromUint64(pp.OutflowCapBpsPerYear)).
		Quo(math.NewIntFromUint64(10000).Mul(math.NewIntFromUint64(epy)))
}

// gpuRate is the GPU rate per epoch for gpu_stake_cap of own stake, decay applied.
func gpuRate(pp types.PresenceParams, factorPpm uint64) math.Int {
	return math.NewIntFromUint64(pp.GpuRatePerEpoch).
		Mul(math.NewIntFromUint64(factorPpm)).
		Quo(math.NewIntFromUint64(types.FactorOne))
}

// projectAccounts decodes the project's accounts, sorted by bytes for the binary search below.
func (k Keeper) projectAccounts(p types.Params) ([]sdk.AccAddress, error) {
	out := make([]sdk.AccAddress, 0, len(p.ProjectAddresses))
	for _, a := range p.ProjectAddresses {
		bz, err := k.addressCodec.StringToBytes(a)
		if err != nil {
			return nil, err
		}
		out = append(out, sdk.AccAddress(bz))
	}
	sortAccounts(out)
	return out, nil
}

func sortAccounts(a []sdk.AccAddress) {
	sort.Slice(a, func(i, j int) bool { return bytes.Compare(a[i], a[j]) < 0 })
}

func containsAccount(sorted []sdk.AccAddress, a sdk.AccAddress) bool {
	i := sort.Search(len(sorted), func(i int) bool { return bytes.Compare(sorted[i], a) >= 0 })
	return i < len(sorted) && bytes.Equal(sorted[i], a)
}

// gpuClaims orders the source's list by address and keeps, per address, the claim worth the most: one
// identity, one rate, and the cap bounds it at one full rate whatever the source repeated. Each claim is
// valued on its own (its stake and its share together), so two claims of one address never mix the stake
// of one with the share of another. Project pockets are dropped. It returns the claimants (before any
// amount is paid, for the delegator exclusion) and what each is owed.
func gpuClaims(claims []types.GPUPresence, project []sdk.AccAddress, pp types.PresenceParams, factorPpm uint64) ([]sdk.AccAddress, []payout) {
	rate := gpuRate(pp, factorPpm)
	capStake := math.NewIntFromUint64(pp.GpuStakeCap)
	// rate x min(stake, cap) / cap x min(1, the share of the epoch earned), in one division (R169).
	value := func(cl types.GPUPresence) math.Int {
		stake := math.NewIntFromUint64(cl.OwnStake)
		if stake.GT(capStake) {
			stake = capStake
		}
		share := math.NewIntFromUint64(min(cl.PassedPpm, types.FullPresencePpm))
		return rate.Mul(stake).Mul(share).Quo(capStake.MulRaw(types.FullPresencePpm))
	}
	type valued struct {
		addr sdk.AccAddress
		amt  math.Int
	}
	c := make([]valued, 0, len(claims))
	for _, cl := range claims {
		if len(cl.Address) == 0 || containsAccount(project, cl.Address) {
			continue
		}
		c = append(c, valued{addr: cl.Address, amt: value(cl)})
	}
	sort.SliceStable(c, func(i, j int) bool { return bytes.Compare(c[i].addr, c[j].addr) < 0 })
	merged := c[:0]
	for _, cl := range c {
		if n := len(merged); n > 0 && bytes.Equal(merged[n-1].addr, cl.addr) {
			if cl.amt.GT(merged[n-1].amt) {
				merged[n-1].amt = cl.amt
			}
			continue
		}
		merged = append(merged, cl)
	}

	who := make([]sdk.AccAddress, 0, len(merged))
	var owed []payout
	for _, cl := range merged {
		who = append(who, cl.addr)
		if cl.amt.IsPositive() {
			owed = append(owed, payout{addr: cl.addr, amt: cl.amt})
		}
	}
	return who, owed
}

// delegatorOwed is validator and delegator presence: for each delegation to a bonded validator whose
// delegator is not excluded, its tokens (rounded down) times the rate of one epoch. The validator's
// commission on that amount goes to its operator account, unless the operator is excluded, in which
// case it stays in the Reserve. Each amount is paid at the withdraw address x/distribution holds for
// the account (the account itself when it set none); an address that cannot be read pays nothing,
// never the account in its place, and is counted in unpaid. The result is merged by recipient.
func (k Keeper) delegatorOwed(ctx context.Context, pp types.PresenceParams, factorPpm uint64, excluded []sdk.AccAddress) (owed []payout, unpaid int, err error) {
	payTo := func(a sdk.AccAddress) (sdk.AccAddress, bool) {
		w, err := k.deps.distr.GetDelegatorWithdrawAddr(ctx, a)
		if err != nil || len(w) == 0 {
			unpaid++
			return nil, false
		}
		return w, true
	}
	sk := k.deps.staking
	bonded, err := sk.GetBondedValidatorsByPower(ctx)
	if err != nil {
		return nil, 0, err
	}
	den := math.NewIntFromUint64(10000).
		Mul(math.NewIntFromUint64(types.FactorOne)).
		Mul(math.NewIntFromUint64(pp.EpochsPerYear()))
	num := math.NewIntFromUint64(pp.DelegatorRateBpsPerYear).Mul(math.NewIntFromUint64(factorPpm))
	for _, v := range bonded {
		if v.DelegatorShares.IsZero() {
			continue
		}
		valBz, err := sk.ValidatorAddressCodec().StringToBytes(v.OperatorAddress)
		if err != nil {
			return nil, 0, err
		}
		operator := sdk.AccAddress(valBz)
		dels, err := sk.GetValidatorDelegations(ctx, sdk.ValAddress(valBz))
		if err != nil {
			return nil, 0, err
		}
		commission := math.ZeroInt()
		for _, d := range dels {
			delBz, err := k.addressCodec.StringToBytes(d.DelegatorAddress)
			if err != nil {
				return nil, 0, err
			}
			if containsAccount(excluded, delBz) {
				continue
			}
			amt := v.TokensFromShares(d.Shares).TruncateInt().Mul(num).Quo(den)
			if !amt.IsPositive() {
				continue
			}
			c := math.LegacyNewDecFromInt(amt).Mul(v.Commission.Rate).TruncateInt()
			if c.IsNegative() || c.GT(amt) {
				c = math.ZeroInt()
			}
			commission = commission.Add(c)
			if net := amt.Sub(c); net.IsPositive() {
				to, ok := payTo(sdk.AccAddress(delBz))
				if !ok {
					// The delegation is not paid, and neither is the commission on it.
					commission = commission.Sub(c)
					continue
				}
				owed = append(owed, payout{addr: to, amt: net})
			}
		}
		if commission.IsPositive() && !containsAccount(excluded, operator) {
			if to, ok := payTo(operator); ok {
				owed = append(owed, payout{addr: to, amt: commission})
			}
		}
	}
	return mergePayouts(owed), unpaid, nil
}

// closePeriod applies the decay that ends a period and rolls the trailing year. reserve is the
// Reserve after this epoch's payments: the smaller of the two readings, so the brake engages no later.
func closePeriod(st *types.PresenceState, pp types.PresenceParams, reserve uint64) (braked bool) {
	keep := 0
	if pp.PeriodsPerYear > 1 {
		keep = int(pp.PeriodsPerYear - 1)
	}
	// A vote that shortens the year leaves more closed periods in the state than the year holds; only
	// the newest of them are read, and the roll below drops the others.
	past := st.PastPeriodOutflows
	if len(past) > keep {
		past = past[len(past)-keep:]
	}
	trailing := math.NewIntFromUint64(st.PeriodOutflow)
	for _, o := range past {
		trailing = trailing.Add(math.NewIntFromUint64(o))
	}
	decay := pp.DecayBps
	// The brake acts through the decay; with the decay off it changes nothing and is not reported.
	if pp.BrakeEnabled && pp.DecayEnabled && trailing.MulRaw(10000).GT(math.NewIntFromUint64(reserve).Mul(math.NewIntFromUint64(pp.BrakeThresholdBps))) {
		decay = pp.BrakeDecayBps
		braked = true
	}
	if pp.DecayEnabled {
		f := st.FactorPpm * (10000 - decay) / 10000 // factor <= 10^6, so the product fits
		if f < pp.FloorPpm {
			f = pp.FloorPpm
		}
		st.FactorPpm = f
	}
	past = append(append([]uint64{}, past...), st.PeriodOutflow)
	if len(past) > keep {
		past = past[len(past)-keep:]
	}
	if len(past) == 0 {
		past = nil
	}
	st.PastPeriodOutflows = past
	st.PeriodOutflow = 0
	st.EpochInPeriod = 0
	return braked
}

func udndr(amt math.Int) sdk.Coins { return sdk.NewCoins(sdk.NewCoin("udndr", amt)) }

// runPresenceEpoch runs one epoch of the presence model at height h; last is the height of the
// previous epoch, the start of the window the GPU source reports on.
func (k Keeper) runPresenceEpoch(ctx context.Context, h, last uint64, p types.Params) error {
	sdkCtx := sdk.UnwrapSDKContext(ctx)
	pp := p.PresenceOrZero()
	modAddr := authtypes.NewModuleAddress(types.ModuleName)

	reserve, err := poolValue(ctx, k.Reserve)
	if err != nil {
		return k.deferEpoch(ctx, h, Release{}, deferReasonPoolUnreadable, err)
	}
	work, err := poolValue(ctx, k.WorkPool)
	if err != nil {
		return k.deferEpoch(ctx, h, Release{}, deferReasonPoolUnreadable, err)
	}
	avail, err := poolValue(ctx, k.AvailPool)
	if err != nil {
		return k.deferEpoch(ctx, h, Release{}, deferReasonPoolUnreadable, err)
	}
	// The judges' fees are coins this module holds for the judges (judge_pay.go): counted in the
	// identity, so that the sweep never takes them.
	judgeFees, err := poolValue(ctx, k.JudgeFees)
	if err != nil {
		return k.deferEpoch(ctx, h, Release{}, deferReasonPoolUnreadable, err)
	}
	required := math.NewIntFromUint64(reserve).Add(math.NewIntFromUint64(work)).Add(math.NewIntFromUint64(avail)).Add(math.NewIntFromUint64(judgeFees))
	spendable := k.bankKeeper.SpendableCoins(ctx, modAddr).AmountOf("udndr")
	if spendable.LT(required) {
		return k.deferEpoch(ctx, h, Release{}, deferReasonUnbackedAccounting, nil)
	}
	st, err := k.presenceState(ctx)
	if err != nil {
		return k.deferEpoch(ctx, h, Release{}, deferReasonPresenceStateUnreadable, err)
	}
	project, err := k.projectAccounts(p)
	if err != nil {
		return k.deferEpoch(ctx, h, Release{}, deferReasonProjectAddress, err)
	}

	var swept uint64
	if pp.SweepEnabled {
		if surplus := spendable.Sub(required); surplus.IsPositive() && surplus.IsUint64() && reserve+surplus.Uint64() > reserve {
			swept = surplus.Uint64()
			reserve += swept
		}
	}

	// The supply delta is reported, not used: this model has no demand gate.
	curSupply := k.bankKeeper.GetSupply(ctx, "udndr").Amount.Uint64()
	var demand uint64
	if lastSupply, lsErr := k.LastSupply.Get(ctx); lsErr == nil && lastSupply > curSupply {
		demand = lastSupply - curSupply
	}

	// What each role is owed. The judges' seat complement belongs here too, under the same cap.
	gpuStatus := roleOff
	var gpuWho []sdk.AccAddress
	var gpu []payout
	if pp.GpuEnabled {
		switch src := k.deps.source; {
		case src == nil:
			gpuStatus = roleNoSource
			sdkCtx.Logger().Error("emission: GPU presence is on and no presence source is wired, so it pays nothing", "height", h)
		default:
			claims, serr := src.GPUPresence(ctx, last, h)
			if serr != nil {
				gpuStatus = roleSourceFail
				sdkCtx.Logger().Error("emission: the presence source failed, GPU presence pays nothing this epoch", "height", h, "err", serr.Error())
				break
			}
			gpuStatus = rolePaid
			gpuWho, gpu = gpuClaims(claims, project, pp, st.FactorPpm)
			gpu, gpuStatus = k.toPayees(ctx, h, gpu, gpuStatus)
		}
	}
	delegStatus := roleOff
	var vals []payout
	if pp.DelegatorEnabled {
		if k.deps.staking == nil || k.deps.distr == nil {
			delegStatus = roleNoSource
			sdkCtx.Logger().Error("emission: delegator presence is on and x/staking or x/distribution is not wired, so it pays nothing", "height", h)
		} else {
			excluded := append(append([]sdk.AccAddress{}, project...), gpuWho...)
			sortAccounts(excluded)
			v, unpaid, derr := k.delegatorOwed(ctx, pp, st.FactorPpm, excluded)
			switch {
			case derr != nil:
				delegStatus = roleSourceFail
				sdkCtx.Logger().Error("emission: x/staking could not be read, delegator presence pays nothing this epoch", "height", h, "err", derr.Error())
			case unpaid > 0:
				delegStatus = rolePayeeFail
				sdkCtx.Logger().Error("emission: withdraw addresses could not be read, their delegator presence stays in the Reserve", "height", h, "unpaid", unpaid)
				vals = v
			default:
				delegStatus = rolePaid
				vals = v
			}
		}
	}

	// The judges' seats and the complement owed from the Reserve, and the G90 dues (judge_pay.go).
	je := k.judgesOwed(ctx, h, pp, st.FactorPpm, judgeFees)
	unwound, unwoundStatus := k.unwoundOwed(ctx, h)

	owed := math.ZeroInt()
	for _, g := range gpu {
		owed = owed.Add(g.amt)
	}
	for _, v := range vals {
		owed = owed.Add(v.amt)
	}
	for _, u := range unwound {
		owed = owed.Add(u.amt)
	}
	owed = owed.Add(je.complement)
	budget := outflowCap(reserve, pp)
	prorata := owed.GT(budget)
	if prorata {
		for i := range gpu {
			gpu[i].amt = gpu[i].amt.Mul(budget).Quo(owed)
		}
		for i := range vals {
			vals[i].amt = vals[i].amt.Mul(budget).Quo(owed)
		}
		for i := range unwound {
			unwound[i].amt = unwound[i].amt.Mul(budget).Quo(owed)
		}
		je.complement = je.complement.Mul(budget).Quo(owed)
	}
	judges := je.payouts(pp, judgeFees)

	// One transfer per recipient, each in its own cache context.
	pay := func(list []payout, role string) (math.Int, int) {
		paid, failed := math.ZeroInt(), 0
		for _, o := range list {
			if !o.amt.IsPositive() {
				continue
			}
			cc, write := sdkCtx.CacheContext()
			if err := k.sendPayout(cc, o); err != nil {
				failed++
				sdkCtx.Logger().Error("emission: presence transfer refused, the amount stays in the Reserve",
					"height", h, "role", role, "recipient", o.addr.String(), "err", err.Error())
				continue
			}
			write()
			paid = paid.Add(o.amt)
		}
		return paid, failed
	}
	paidGPU, failedGPU := pay(gpu, "gpu")
	if failedGPU > 0 {
		gpuStatus = roleFailed
	}
	paidDeleg, failedDeleg := pay(vals, "delegator")
	if failedDeleg > 0 {
		delegStatus = roleFailed
	}

	paidJudge, failedJudge := pay(judges, "judge")
	judgeStatus := je.status
	if failedJudge > 0 {
		judgeStatus = roleFailed
	}
	// The judges are paid from their fees first and from the Reserve for the rest, which is at most
	// the complement left after the cap: every judge amount is a share of fees + complement.
	fromFees := paidJudge
	if fromFees.GT(math.NewIntFromUint64(judgeFees)) {
		fromFees = math.NewIntFromUint64(judgeFees)
	}
	fromReserve := paidJudge.Sub(fromFees)

	paidUnwound, failedUnwound := pay(unwound, "unwound")
	if failedUnwound > 0 {
		unwoundStatus = roleFailed
	}

	paid := paidGPU.Add(paidDeleg).Add(fromReserve).Add(paidUnwound) // <= budget <= reserve
	reserve -= paid.Uint64()
	st.GpuPaidTotal += paidGPU.Uint64()
	st.DelegatorPaidTotal += paidDeleg.Uint64()
	judgeFees -= fromFees.Uint64()
	st.SweptTotal += swept
	st.PeriodOutflow += paid.Uint64()
	st.EpochInPeriod++
	closed, braked := false, false
	if st.EpochInPeriod >= pp.PeriodEpochs {
		closed = true
		braked = closePeriod(&st, pp, reserve)
	}

	if err := k.Reserve.Set(ctx, reserve); err != nil {
		return err
	}
	if paidUnwound.IsPositive() {
		if err := addItem(ctx, k.UnwoundPaidTotal, paidUnwound.Uint64()); err != nil {
			return err
		}
	}
	if paidJudge.IsPositive() {
		if err := k.JudgeFees.Set(ctx, judgeFees); err != nil {
			return err
		}
		if err := addItem(ctx, k.JudgePaidTotal, paidJudge.Uint64()); err != nil {
			return err
		}
	}
	if err := k.Presence.Set(ctx, st); err != nil {
		return err
	}
	if err := k.LastEpoch.Set(ctx, h); err != nil {
		return err
	}
	if err := k.LastSupply.Set(ctx, curSupply); err != nil {
		return err
	}

	sdkCtx.EventManager().EmitEvent(sdk.NewEvent(
		"emission_presence_epoch",
		sdk.NewAttribute("height", strconv.FormatUint(h, 10)),
		sdk.NewAttribute("factor_ppm", strconv.FormatUint(st.FactorPpm, 10)),
		sdk.NewAttribute("cap", budget.String()),
		sdk.NewAttribute("owed", owed.String()),
		sdk.NewAttribute("prorata", strconv.FormatBool(prorata)),
		sdk.NewAttribute("gpu", gpuStatus),
		sdk.NewAttribute("gpu_paid", paidGPU.String()),
		sdk.NewAttribute("delegator", delegStatus),
		sdk.NewAttribute("delegator_paid", paidDeleg.String()),
		sdk.NewAttribute("judge", judgeStatus),
		sdk.NewAttribute("judge_paid", paidJudge.String()),
		sdk.NewAttribute("judge_from_reserve", fromReserve.String()),
		sdk.NewAttribute("judge_fees_left", strconv.FormatUint(judgeFees, 10)),
		sdk.NewAttribute("unwound", unwoundStatus),
		sdk.NewAttribute("unwound_paid", paidUnwound.String()),
		sdk.NewAttribute("swept", strconv.FormatUint(swept, 10)),
		sdk.NewAttribute("period_closed", strconv.FormatBool(closed)),
		sdk.NewAttribute("braked", strconv.FormatBool(braked)),
		sdk.NewAttribute("demand", strconv.FormatUint(demand, 10)),
		sdk.NewAttribute("reserve_left", strconv.FormatUint(reserve, 10)),
	))
	return nil
}
