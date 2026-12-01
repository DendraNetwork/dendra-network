package keeper

import (
	"context"

	"cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

// The judges' pay, the emission side (consensus epoch 16, G40 and G58; the x/jobs side is
// x/jobs/keeper/judge_pay.go).
//
// x/jobs sends the judges' share of each job here at its finality and has it counted in JudgeFees
// (AddJudgeFees). The coins are in the module account, so the identity counts them beside the Reserve
// and the two pools: without that, the sweep would read them as surplus and move them into the
// Reserve, and the judges would never see them.
//
// At each presence epoch the judges are paid, per seat, from two sources: the fees waiting in
// JudgeFees, and a complement from the Reserve, judge_complement_bps of those fees times the decay
// factor. The complement is owed from the Reserve like any presence, so it shares the single outflow
// cap pro rata with GPU and delegator presence. The total, fees and complement together, is then
// bounded by judge_pay_cap_per_epoch, and shared among the judges by their shares. What is not paid
// (no seat this epoch, the cap, a refused transfer, the rounding) stays: the fees in JudgeFees for the
// next epoch, the complement in the Reserve.

const roleNoSeats = "no_seats"

// AddJudgeFees counts judges' fees x/jobs has just sent to this module account (types.EmissionKeeper
// in x/jobs). The transfer and this count happen in one cache context on the x/jobs side.
func (k Keeper) AddJudgeFees(ctx context.Context, amt uint64) error {
	return addItem(ctx, k.JudgeFees, amt)
}

// judgeEpoch is the judges' part of one presence epoch, before and after the cap.
type judgeEpoch struct {
	status     string
	seats      []payout // shares per payee, merged by address (amt holds the shares)
	shares     math.Int
	complement math.Int // owed from the Reserve, before the outflow cap
}

// judgesOwed reads the seats of the epoch and computes the complement owed from the Reserve. It runs
// after the epoch's deferral checks, because reading the seats forgets them.
func (k Keeper) judgesOwed(ctx context.Context, h uint64, pp types.PresenceParams, factorPpm, fees uint64) judgeEpoch {
	je := judgeEpoch{status: roleNoSource, shares: math.ZeroInt(), complement: math.ZeroInt()}
	src := k.deps.judges
	if src == nil {
		if fees > 0 {
			sdk.UnwrapSDKContext(ctx).Logger().Error("emission: judges' fees are waiting and no judge pay source is wired, so nobody is paid", "height", h, "judge_fees", fees)
		}
		return je
	}
	got, err := src.TakeJudgeSeats(ctx)
	if err != nil {
		je.status = roleSourceFail
		sdk.UnwrapSDKContext(ctx).Logger().Error("emission: the judge pay source failed, the judges are paid nothing this epoch", "height", h, "err", err.Error())
		return je
	}
	list := make([]payout, 0, len(got))
	for _, s := range got {
		if len(s.Payee) == 0 || s.Shares == 0 {
			continue
		}
		o := payout{addr: s.Payee, amt: math.NewIntFromUint64(s.Shares)}
		if s.Held && s.MinerId != "" {
			o.heldMiner = s.MinerId // paid through src.PayJudgeSeat (sendPayout)
		}
		list = append(list, o)
	}
	je.seats = mergePayouts(list)
	for _, s := range je.seats {
		je.shares = je.shares.Add(s.amt)
	}
	if !je.shares.IsPositive() {
		je.status = roleNoSeats
		return je
	}
	je.status = rolePaid
	je.complement = math.NewIntFromUint64(fees).
		Mul(math.NewIntFromUint64(pp.JudgeComplementBps)).
		Mul(math.NewIntFromUint64(factorPpm)).
		Quo(math.NewIntFromUint64(10000).Mul(math.NewIntFromUint64(types.FactorOne)))
	// The judges' cap bounds fees and complement together (`payouts`), so a complement above what the cap
	// leaves over the fees would never be paid; owed in full, it would still take its share of the single
	// outflow cap from every other role. It is owed only up to that room.
	room := math.ZeroInt()
	if pp.JudgePayCapPerEpoch > fees {
		room = math.NewIntFromUint64(pp.JudgePayCapPerEpoch - fees)
	}
	je.complement = math.MinInt(je.complement, room)
	return je
}

// unwoundOwed (G90) reads what the honest primaries of unwound audits are owed since the last epoch,
// merged by payee. Owed from the Reserve, so it shares the single outflow cap with every presence.
// Reading forgets the dues, so it runs after the epoch's deferral checks; what the cap leaves unpaid
// stays in the Reserve.
func (k Keeper) unwoundOwed(ctx context.Context, h uint64) ([]payout, string) {
	src := k.deps.judges
	if src == nil {
		return nil, roleNoSource
	}
	got, err := src.TakeUnwoundDues(ctx)
	if err != nil {
		sdk.UnwrapSDKContext(ctx).Logger().Error("emission: the G90 source failed, no unwound primary is paid this epoch", "height", h, "err", err.Error())
		return nil, roleSourceFail
	}
	list := make([]payout, 0, len(got))
	for _, d := range got {
		if len(d.Payee) == 0 || d.Amount == 0 {
			continue
		}
		list = append(list, payout{addr: d.Payee, amt: math.NewIntFromUint64(d.Amount)})
	}
	if len(list) == 0 {
		return nil, roleNoSeats
	}
	return mergePayouts(list), rolePaid
}

// payouts is what each judge is paid this epoch: the fees and the complement left after the outflow
// cap, bounded by judge_pay_cap_per_epoch, shared by shares, rounded down.
func (je judgeEpoch) payouts(pp types.PresenceParams, fees uint64) []payout {
	if !je.shares.IsPositive() {
		return nil
	}
	budget := math.NewIntFromUint64(fees).Add(je.complement)
	if limit := math.NewIntFromUint64(pp.JudgePayCapPerEpoch); budget.GT(limit) {
		budget = limit
	}
	out := make([]payout, 0, len(je.seats))
	for _, s := range je.seats {
		if amt := budget.Mul(s.amt).Quo(je.shares); amt.IsPositive() {
			out = append(out, payout{addr: s.addr, amt: amt, heldMiner: s.heldMiner})
		}
	}
	return out
}

// sendPayout makes one transfer of a presence epoch out of this module account: a held seat pay through the
// judge pay source, which holds the open phase's share of it in x/jobs (types.JudgePaySource.PayJudgeSeat),
// every other payout straight to its account. Either way the whole amount leaves this module account, and a
// refused transfer moves nothing.
func (k Keeper) sendPayout(ctx context.Context, o payout) error {
	if o.heldMiner != "" {
		if src := k.deps.judges; src != nil {
			return src.PayJudgeSeat(ctx, types.ModuleName, o.heldMiner, o.addr, o.amt.Uint64())
		}
	}
	return k.bankKeeper.SendCoinsFromModuleToAccount(ctx, types.ModuleName, o.addr, udndr(o.amt))
}
