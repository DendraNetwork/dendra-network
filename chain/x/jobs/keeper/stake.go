package keeper

import (
	"context"
	"errors"
	"math"
	"math/bits"
	"strings"

	"cosmossdk.io/collections"
	sdkmath "cosmossdk.io/math"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// Epoch 16, the stake (G57). Miner.Stake is the miner's own stake; nothing else is delegated to it.
//
// setMinerStake is the only place that writes Miner.Stake on a stored miner: the slash, the
// restitution credits, MsgAddStake, MsgUnbondStake and the exits go through it, so the low-water mark
// GPU presence pays on (presence_source.go) sees every change. A grep test holds the rule
// (stake_single_writer_test.go).
func (k Keeper) setMinerStake(ctx context.Context, key string, miner *types.Miner, newStake uint64) error {
	before := miner.Stake
	miner.Stake = newStake
	if err := k.Miner.Set(ctx, key, *miner); err != nil {
		return err
	}
	if err := k.noteStakeChange(ctx, key, before, newStake); err != nil {
		return err
	}
	if newStake < before {
		k.noteWelcomeWithheld(ctx, key, *miner)
	}
	return nil
}

// welcomeWithheldRemedy is what the welcome_withheld event tells the miner to do.
const welcomeWithheldRemedy = "this miner holds no entry into the welcome of the open phase (no place in the registration " +
	"cap, no valid card): it keeps the welcome's restrictions and gets nothing beyond its own stake; to enter it, stake back " +
	"to min_stake, then withdraw under it, which takes a place in the registration window, or hold a valid card"

// noteWelcomeWithheld tells a miner whose stake just fell that the welcome withholds its privileges from it
// (welcomeWithheld) for want of an entry: during the open phase, under min_stake, the cap on, no place and no
// valid card, and no conviction, which no place would undo. A slash, the authority's or the availability one, and
// a withdrawal from under min_stake reach it; a raise of min_stake and an extended phase change no stake and emit
// nothing. It writes no state; params it cannot read tell nothing.
func (k Keeper) noteWelcomeWithheld(ctx context.Context, key string, m types.Miner) {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return
	}
	now := blockUnix(ctx)
	if !openPhaseWelcomes(p, m.Stake, now) || k.welcomeAdmitted(ctx, p, key, m.Creator, now) || k.welcomeRevoked(ctx, key) {
		return
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("welcome_withheld",
		sdk.NewAttribute("miner_id", key),
		sdk.NewAttribute("stake_udndr", sdkmath.NewIntFromUint64(m.Stake).String()),
		sdk.NewAttribute("min_stake_udndr", sdkmath.NewIntFromUint64(p.MinStake).String()),
		sdk.NewAttribute("remedy", welcomeWithheldRemedy)))
}

// creditStake adds amt to a stored miner's stake: the restitution of a slash a later verdict undid.
// The coins are already in the module; only the account moves. An overflow is refused, never wrapped.
func (k Keeper) creditStake(ctx context.Context, key string, miner *types.Miner, amt uint64) error {
	sum, carry := bits.Add64(miner.Stake, amt, 0)
	if carry != 0 {
		return errors.New("stake credit overflows uint64")
	}
	return k.setMinerStake(ctx, key, miner, sum)
}

// noteStakeChange keeps the smallest stake of the presence window still open. The low only goes
// down: an addition in the middle of a window does not raise what the window pays on.
func (k Keeper) noteStakeChange(ctx context.Context, key string, before, after uint64) error {
	h := sdk.UnwrapSDKContext(ctx).BlockHeight()
	rec, err := k.StakeLow.Get(ctx, key)
	switch {
	case errors.Is(err, collections.ErrNotFound):
		// No record: the miner has no window yet, so its window starts here and pays nothing for the
		// blocks before (presence_source.go reads since_height). The low is the smaller of the two
		// stakes, which covers the stake the miner held up to this block.
		rec = types.StakeLow{SinceHeight: h, Low: min(before, after)}
	case err != nil:
		return err
	default:
		rec.Low = min(rec.Low, after)
	}
	return k.StakeLow.Set(ctx, key, rec)
}

// capWeight bounds a weight by a cap. A cap of 0 is never valid (Validate), so it is only met with
// unreadable params; every positive weight then counts as 1, a uniform draw ordered by the hash.
// Returning the raw weight would restore the monopoly the cap prevents, and returning 0 would order
// the draw by miner id, which anyone can predict.
func capWeight(w, cap uint64) uint64 {
	if cap == 0 {
		if w > 0 {
			return 1
		}
		return 0
	}
	return min(w, cap)
}

// blockUnix is the block time in unix seconds.
func blockUnix(ctx context.Context) int64 {
	return sdk.UnwrapSDKContext(ctx).BlockTime().Unix()
}

// openPhaseActive says whether the open phase is on at this block time: enabled and before its end.
func openPhaseActive(p types.Params, now int64) bool {
	o := p.OpenPhaseOrZero()
	return o.Enabled && now < o.EndTime
}

// The two roles of the stake (R272, R273). No role is stored: each reader applies the minimum of what it
// grants. The work draw, its cover, the held share of a job pay and GPU presence read min_stake, the minimum of
// a miner; the juries and their weights read judgeMinStake, the minimum of a judge alone. An identity that works
// and judges therefore needs min_stake, the larger of the two (Validate). The held share of the seat pay reads the
// minimum of the identity's role (seatRoleMin): min_stake for one the work draw can take, else the judge's.

// judgeMinStake is the minimum of a judge alone: stake.judge_min_stake_udndr, or min_stake when it is 0 (one
// minimum for both roles, the rule before R273).
func judgeMinStake(p types.Params) uint64 {
	if j := p.StakeOrZero().JudgeMinStakeUdndr; j > 0 {
		return j
	}
	return p.MinStake
}

// requiredStake is the stake a miner must hold at this block time (requiredStakeFor on min_stake).
// GPU presence pays nothing on a stake below it, the work draw does not take a miner below it
// (committee.go::drawEligibleAt), and the welcome withholds its privileges below it (welcomeWithheldFor).
func requiredStake(p types.Params, now int64) uint64 { return requiredStakeFor(p, now, p.MinStake) }

// judgeRequiredStake is the stake a juror must hold at this block time (requiredStakeFor on judgeMinStake):
// both jury draws take nobody below it (juryStakeAllowed).
func judgeRequiredStake(p types.Params, now int64) uint64 {
	return requiredStakeFor(p, now, judgeMinStake(p))
}

// registrationStake is the stake CreateMiner asks, and at which a registration is free of fees
// (free_work.go::freeWorkMiner): the lower of the two required stakes, since a registration does not say what
// the identity will do. Each reader then asks its own (requiredStake, judgeRequiredStake).
func registrationStake(p types.Params, now int64) uint64 {
	return min(requiredStake(p, now), judgeRequiredStake(p, now))
}

// requiredStakeFor is the stake a role whose minimum is roleMin must hold at this block time: roleMin, or
// during the open phase the entry stake rising in a straight line to roleMin between ramp_start_time and
// ramp_end_time. Validate keeps the entry stake at or below both minimums, so the ramp never goes down; an entry
// stake above roleMin, which it refuses, is returned as it is, as the kit computes it
// (cmd/dendra-miner/internal/identity/testdata/required_stake_vectors.json).
func requiredStakeFor(p types.Params, now int64, roleMin uint64) uint64 {
	o := p.OpenPhaseOrZero()
	if !openPhaseActive(p, now) || now >= o.RampEndTime {
		return roleMin
	}
	if now <= o.RampStartTime || o.EntryStakeUdndr >= roleMin {
		return o.EntryStakeUdndr
	}
	// entry + (min - entry) x elapsed / span, in 128 bits: the product of a stake and a duration in
	// seconds does not fit 64 bits.
	span := uint64(o.RampEndTime - o.RampStartTime)
	elapsed := uint64(now - o.RampStartTime)
	hi, lo := bits.Mul64(roleMin-o.EntryStakeUdndr, elapsed)
	q, _ := bits.Div64(hi, lo, span) // hi < span since elapsed < span, so Div64 cannot panic
	return o.EntryStakeUdndr + q
}

// isNewcomer says whether the miner registered less than stake.newcomer_seconds ago. A miner with no
// registration time (registered before epoch 16) is not a newcomer.
func (k Keeper) isNewcomer(ctx context.Context, key string, sp types.StakeParams, now int64) bool {
	if sp.NewcomerSeconds == 0 {
		return false
	}
	t, err := k.MinerRegisteredTime.Get(ctx, key)
	if err != nil {
		return false
	}
	return now >= t && uint64(now-t) < sp.NewcomerSeconds
}

// openPhaseWelcomes says whether the open phase welcomes, at this block time, a miner whose own stake is
// `stake`: the phase is on and the stake is below min_stake, the stake the phase waives. It is the one
// criterion of the welcome, and six readers apply it: restrictedMiner, drawWeight and coversJob on the miner's
// stake, heldPayShare on the stake of the miner it pays, presence_source.go::GPUPresence on the stake that counts
// over the window, and audit_sampling.go::welcomeAuditArmed on the stake of a job's primary. Those that grant a
// privilege read welcomeWithheld too (welcomeOf: a conviction, or no entry through the registration cap), those
// that set a restriction do not. It reads min_stake and not the required stake: a restriction holds for every
// miner below min_stake during the phase, while the privileges follow the required stake of the moment
// (welcomeWithheldFor, R273), so that the ramp reaches a miner without stake before the phase ends (G122 read
// the welcome from min_stake alone, when the R189 schedule kept the required stake at 0 for the whole phase).
// Validate keeps the required stake at or below min_stake, so a miner below the required stake is welcomed too.
func openPhaseWelcomes(p types.Params, stake uint64, now int64) bool {
	return openPhaseWelcomesFor(p, stake, now, p.MinStake)
}

// openPhaseWelcomesFor is the welcome's criterion for a role whose minimum is roleMin: the phase is on and the
// stake is below roleMin. A miner's welcome is openPhaseWelcomes; a juror's reads judgeMinStake (jurorWeight,
// judgeHeldShare).
func openPhaseWelcomesFor(p types.Params, stake uint64, now int64, roleMin uint64) bool {
	return openPhaseActive(p, now) && stake < roleMin
}

// welcomeRevoked says whether a cheating conviction withdrew the miner's welcome: WelcomeRevoked holds an
// entry for it (G125, R192). slash_miner.go::slashMiner writes one per conviction, keyed by the job, an
// upheld dispute of that job lifts it (liftWelcomeRevocation), and no exit removes it (clearStakeState does
// not touch it), so leaving and registering the same id again does not bring the welcome back. It reads the
// first entry of the miner's prefix and no more. A read error counts as withdrawn: a withdrawal only ever
// tightens a bound (welcomeOf), and a record that cannot be read grants nothing.
func (k Keeper) welcomeRevoked(ctx context.Context, minerID string) bool {
	found := false
	err := k.WelcomeRevoked.Walk(ctx, collections.NewPrefixedPairRange[string, string](minerID),
		func(collections.Pair[string, string]) (bool, error) {
			found = true
			return true, nil
		})
	return found || err != nil
}

// revokeWelcome records a cheating conviction of the miner on jobID (empty for a conviction without a job),
// which withdraws its welcome (welcomeRevoked).
func (k Keeper) revokeWelcome(ctx context.Context, minerID, jobID string) error {
	if minerID == "" {
		return nil
	}
	if err := k.WelcomeRevoked.Set(ctx, collections.Join(minerID, jobID)); err != nil {
		return err
	}
	sdk.UnwrapSDKContext(ctx).EventManager().EmitEvent(sdk.NewEvent("welcome_revoked",
		sdk.NewAttribute("miner_id", minerID),
		sdk.NewAttribute("job_id", jobID)))
	return nil
}

// liftWelcomeRevocation removes the withdrawal the conviction of jobID brought to the miner, when an upheld
// dispute overturns that conviction (the two callers of slash_miner.go::restitutionOwed). Another conviction
// of the same miner keeps its own entry, and with it the withdrawal.
func (k Keeper) liftWelcomeRevocation(ctx context.Context, minerID, jobID string) error {
	return k.WelcomeRevoked.Remove(ctx, collections.Join(minerID, jobID))
}

// welcomeAdmissionRecorded says whether the miner carries the mark of an entry into the welcome through the
// registration cap (registration_cap.go::admitRegistration). A mark that cannot be read is no mark.
func (k Keeper) welcomeAdmissionRecorded(ctx context.Context, minerID string) bool {
	ok, err := k.WelcomeAdmitted.Has(ctx, minerID)
	return ok && err == nil
}

// welcomeAdmitted says whether the welcome may grant its privileges to a miner below min_stake during the open
// phase (G125): the cap is off and limits nobody, the miner entered through the registration cap
// (welcomeAdmissionRecorded), or its creator holds a valid card now, which the cap exempts
// (registration_cap.go::admitRegistration) and which admits only while it is valid: an entry by card leaves no
// mark. A miner may reach a stake under min_stake without passing the cap: a
// slash that is not a cheating conviction, a raise of min_stake, an extended or reopened phase. Such a miner is
// welcomed on its stake (openPhaseWelcomes) and keeps every restriction of the welcome, but its privileges are
// withheld as a conviction withholds them (welcomeOf): a place, a card or a cap that is off is the only entry
// into them.
func (k Keeper) welcomeAdmitted(ctx context.Context, p types.Params, minerID, creator string, now int64) bool {
	return !p.RegistrationCapOrZero().Enabled || k.welcomeAdmissionRecorded(ctx, minerID) || k.validCard(ctx, creator, now)
}

// welcomeWithheld says whether the welcome withholds its privileges from a miner it welcomes on its stake
// (openPhaseWelcomes): welcomeWithheldFor on min_stake.
func (k Keeper) welcomeWithheld(ctx context.Context, p types.Params, minerID, creator string, stake uint64, now int64) bool {
	return k.welcomeWithheldFor(ctx, p, minerID, creator, stake, p.MinStake, now)
}

// welcomeWithheldFor says whether the welcome withholds its privileges from an identity it welcomes on its
// stake for a role whose minimum is roleMin: the stake is below the stake the role requires at this block time
// (requiredStakeFor, R273: the welcome compares the stake to the required stake of the moment, so the ramp of
// the open phase reaches the registered as well as the new), a conviction withdrew them (welcomeRevoked), or
// the identity never entered the welcome through the registration cap (welcomeAdmitted). It keeps the
// restrictions of the welcome either way (welcomeOf).
func (k Keeper) welcomeWithheldFor(ctx context.Context, p types.Params, minerID, creator string, stake, roleMin uint64, now int64) bool {
	return stake < requiredStakeFor(p, now, roleMin) || k.welcomeRevoked(ctx, minerID) || !k.welcomeAdmitted(ctx, p, minerID, creator, now)
}

// welcome is what the welcome makes of a miner at a block time.
type welcome struct {
	newcomer bool // registered less than stake.newcomer_seconds ago (isNewcomer)
	welcomed bool // the open phase waives min_stake for its own stake (openPhaseWelcomes)
	// revoked: the welcome grants it nothing beyond its own stake. A conviction withdrew its welcome
	// (welcomeRevoked), or, welcomed on its stake, it never entered through the registration cap
	// (welcomeWithheld).
	revoked bool
}

// welcomeOf reads the welcome of a miner. The withdrawal is read only for a miner the welcome covers, so the
// draw reads nothing more for a staked one; the admission only for a miner welcomed on its stake, since the
// newcomer's rules come with its registration, not with the welcome. A newcomer out of the phase and under
// min_stake has its privileges withheld as well: the newcomer's entry weight and cap stand for the stake it
// registered with, not for a stake it has withdrawn.
//
// A withdrawal removes privileges, never a restriction (G125): for each bound the welcome sets, a convicted
// miner gets the stricter of the bound it would have without the withdrawal and the ordinary bound on its own
// stake. What it loses are the privileges: the jobs up to the cap beyond what its stake covers (coversJob), the
// entry weight beyond its stake (drawWeight), the presence floor beyond its stake
// (presence_source.go::GPUPresence). What it keeps are the restrictions: a newcomer's cap, the held share of its
// pay (heldPayShare), and the high audit rates (audit_sampling.go::highAuditBps). Taking the welcome as a
// whole made a convicted miner an ordinary one on its own stake, and that loosened two bounds: a newcomer that
// had staked 200 DNDR, left 40 by the slash, took jobs eight times the cap and weighed eight times the entry
// weight, and a convicted miner below min_stake was paid without any of its pay held.
//
// The same holds for a miner welcomed on its stake that never entered through the registration cap
// (welcomeAdmitted): it is welcomed, drawn under the welcome's rules and held to its
// restrictions, and gets nothing beyond its own stake.
func (k Keeper) welcomeOf(ctx context.Context, key string, m types.Miner, p types.Params, now int64) welcome {
	w := welcome{newcomer: k.isNewcomer(ctx, key, p.StakeOrZero(), now), welcomed: openPhaseWelcomes(p, m.Stake, now)}
	switch {
	case w.welcomed:
		w.revoked = k.welcomeWithheld(ctx, p, key, m.Creator, m.Stake, now)
	case w.newcomer:
		// Not welcomed, so out of the phase or at min_stake. Out of the phase a newcomer registered at min_stake
		// (requiredStake) and is under it only after a withdrawal or a slash: it keeps the newcomer's cap and
		// audit rate, and no longer the entry weight or the cap's jobs beyond what its own stake covers.
		w.revoked = m.Stake < p.MinStake || k.welcomeRevoked(ctx, key)
	}
	return w
}

// restrictedMiner says whether a miner is drawn under the newcomer rules, and whether it is a newcomer.
// A newcomer takes jobs up to stake.newcomer_max_fee_udndr, whatever it staked. A miner the open phase
// welcomes (openPhaseWelcomes) takes at least those jobs, and beyond them the ones its own stake covers
// (coversJob). A conviction does not change the rules a miner is drawn under; it takes away what they grant
// beyond its own stake (welcomeOf), which coversJob and drawWeight apply. No grant may rest on this flag
// alone: it does not read the withdrawal.
func (k Keeper) restrictedMiner(ctx context.Context, key string, m types.Miner, p types.Params, now int64) (restricted, newcomer bool) {
	w := k.welcomeOf(ctx, key, m, p, now)
	return w.newcomer || w.welcomed, w.newcomer
}

// drawWeight is a miner's weight in the work draw, capped at stake.draw_cap_udndr:
//   - a newcomer weighs stake.zero_stake_draw_weight_udndr, whatever it staked;
//   - during the open phase, a miner below min_stake (openPhaseWelcomes) weighs at least that much;
//   - any other miner weighs its own stake;
//   - a miner whose welcome a conviction withdrew weighs the smaller of the two (welcomeOf): its own stake,
//     at most the entry weight for a newcomer, and without stake nothing.
//
// With the phase on, Params.Validate keeps min_stake at or above the entry weight
// (types/params_stake.go::validateEpoch16), so a miner that reaches min_stake weighs no less than before.
//
// Outside the open phase a miner below min_stake (a slashed one) keeps its own stake as weight, and a
// fully slashed miner stays relegated behind every staked one, as before epoch 16.
func (k Keeper) drawWeight(ctx context.Context, key string, m types.Miner, p types.Params, now int64) uint64 {
	sp := p.StakeOrZero()
	own := capWeight(m.Stake, sp.DrawCapUdndr)
	w := k.welcomeOf(ctx, key, m, p, now)
	var weight uint64
	switch {
	case w.newcomer:
		weight = capWeight(sp.ZeroStakeDrawWeightUdndr, sp.DrawCapUdndr)
	case w.welcomed:
		weight = capWeight(max(m.Stake, sp.ZeroStakeDrawWeightUdndr), sp.DrawCapUdndr)
	default:
		return own
	}
	if w.revoked {
		return min(weight, own)
	}
	return weight
}

// juryWeight is the weight of a juror's own stake in the draw of both juries and in their tallies, capped
// at stake.jury_cap_udndr (jurorWeight adds the welcome). The tallies weigh as the draw does: otherwise a
// juror seated at the cap and holding far more would decide a stake-majority tally alone, which the cap
// exists to prevent.
func juryWeight(stake uint64, p types.Params) uint64 {
	return capWeight(stake, p.StakeOrZero().JuryCapUdndr)
}

// jurorWeight is a juror's weight in the draw of both juries, at its seating and in their tallies, capped at
// stake.jury_cap_udndr (R273 a). During the open phase a juror below the judge's minimum (judgeMinStake) is
// welcomed as a miner below min_stake is (drawWeight): it weighs at least stake.zero_stake_draw_weight_udndr,
// so that a jury of judges without stake can conclude (antievasion.go::juryTally needs a weight) and is drawn
// at random from the seed by the weighted hash, not by its id. The privilege is withheld as the welcome
// withholds it (welcomeWithheldFor on judgeMinStake: a conviction, no entry through the registration cap, a
// stake below the judge's required stake of the moment), and the juror then weighs its own stake. Any other
// juror weighs its own stake. Validate keeps the judge's minimum at or above the entry weight with the phase
// on, so reaching it never lowers a weight.
func (k Keeper) jurorWeight(ctx context.Context, key string, m types.Miner, p types.Params, now int64) uint64 {
	sp := p.StakeOrZero()
	own := juryWeight(m.Stake, p)
	jmin := judgeMinStake(p)
	if !openPhaseWelcomesFor(p, m.Stake, now, jmin) || k.welcomeWithheldFor(ctx, p, key, m.Creator, m.Stake, jmin, now) {
		return own
	}
	return capWeight(max(m.Stake, sp.ZeroStakeDrawWeightUdndr), sp.JuryCapUdndr)
}

// jurorWeightOf is jurorWeight with the params read here, at this block's time. With unreadable params the
// uniform weight of capWeight applies, on the juror's own stake: no welcome is granted on params nobody read.
func (k Keeper) jurorWeightOf(ctx context.Context, key string, m types.Miner) uint64 {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return capWeight(m.Stake, 0)
	}
	return k.jurorWeight(ctx, key, m, p, blockUnix(ctx))
}

// juryStakeAllowed says whether a juror's own stake lets it sit on a jury at this block time: the jury floor
// of the open phase (open_phase.jury_min_stake_udndr) during the phase, and the judge's required stake
// (judgeRequiredStake: the entry stake rising to the judge's minimum, the judge's minimum after the phase).
func juryStakeAllowed(stake uint64, p types.Params, now int64) bool {
	if openPhaseActive(p, now) && stake < p.OpenPhaseOrZero().JuryMinStakeUdndr {
		return false
	}
	return stake >= judgeRequiredStake(p, now)
}

// nashMinStake is the smallest own stake S for which cheating on jobs whose fees sum to fee is -EV under the
// optimistic audit, read per miner instead of at min_stake. It is types/params_stake.go::NashMinStake, the one
// computation of the guard: Params.Validate reads the same one, so that the open phase's welcome never ends in a
// loss of jobs at min_stake. With no audit or no slash no stake suffices, and the answer is MaxUint64.
func nashMinStake(fee uint64, p types.Params) uint64 { return p.NashMinStake(fee) }

// coversJob says whether a miner may be drawn for a job of this fee in optimistic mode, given open, the
// fees of the jobs it already holds open (openJobFees). R171: one stake answers for every job it could
// cheat at once, so its own stake carries the deterrence guard over all of them, this one included; or it
// is drawn under the newcomer rules (a newcomer, or a miner the open phase welcomes: welcomeOf) and that sum is
// at most stake.newcomer_max_fee_udndr.
// A newcomer has the cap alone. A miner the open phase welcomes has the cap or its stake, whichever covers
// more: the welcome never takes from it a job its own stake covers. Nor does its end: with the phase on,
// Params.Validate keeps min_stake at or above the stake that covers a job of the cap
// (types/params_stake.go::validateEpoch16), so a miner that reaches min_stake covers every sum the cap let it
// hold. A miner whose welcome a conviction withdrew has the stricter of the two (welcomeOf): the cover it had,
// and its own stake by the guard; a newcomer, then, the cap and its stake together. In redundant mode the guard
// is dormant, as it always was.
func (k Keeper) coversJob(ctx context.Context, key string, m types.Miner, p types.Params, open, fee uint64, now int64) bool {
	if p.VerificationMode != 1 {
		return true
	}
	total := open + fee
	if total < open {
		total = math.MaxUint64 // saturated: no stake covers more than exists
	}
	w := k.welcomeOf(ctx, key, m, p, now)
	byCap := (w.newcomer || w.welcomed) && total <= p.StakeOrZero().NewcomerMaxFeeUdndr
	if byCap && !w.revoked {
		return true
	}
	byStake := m.Stake >= nashMinStake(total, p)
	if w.revoked {
		return (byCap || !w.newcomer) && byStake
	}
	return !w.newcomer && byStake
}

// openJobFees is, per miner, the sum of the fees of the jobs it holds open: anchored in their work
// committee, neither refunded nor resolved, and either unpaid, or paid with the fee still held or under
// dispute, since such a job can still be lost to a slash. except names the job being drawn, which is not
// one of them yet. A held fee that cannot be read counts (fail closed: it asks for more stake, never less).
//
// G99: the jobs it can count are the live ones (job_live.go::jobIsLive) and the paid ones whose fee is still
// held, so it walks LiveJob, then HeldFee for the jobs LiveJob does not hold, with the same body for both:
// one pass over the jobs in flight for a whole draw, never over the history. The sums saturate, so the
// order of the two passes changes nothing.
func (k Keeper) openJobFees(ctx context.Context, except string) (map[string]uint64, error) {
	out := map[string]uint64{}
	count := func(id string, job types.Job) (bool, error) {
		if id == except || jobEscrowReturned(job.State) || jobIsResolved(job.State) {
			return false, nil
		}
		if jobIsPaid(job.State) && !jobIsDisputed(job.State) {
			if held, hErr := k.HeldFee.Has(ctx, id); hErr == nil && !held {
				return false, nil // paid and released: nothing left to lose on it
			}
		}
		raw, err := k.WorkCommittee.Get(ctx, id)
		if err != nil && !errors.Is(err, collections.ErrNotFound) {
			return true, err
		}
		if err != nil || raw == "" || raw == emptyWorkCommittee {
			return false, nil // not drawn yet, or drawn empty: nobody holds it
		}
		for _, mid := range strings.Split(raw, ",") {
			if s := out[mid] + job.Fee; s >= out[mid] {
				out[mid] = s
			} else {
				out[mid] = math.MaxUint64
			}
		}
		return false, nil
	}
	if err := k.walkLiveJobs(ctx, count); err != nil {
		return out, err
	}
	err := k.HeldFee.Walk(ctx, nil, func(id string, _ uint64) (bool, error) {
		job, err := k.Job.Get(ctx, id)
		if errors.Is(err, collections.ErrNotFound) {
			return false, nil // a fee held for no job: the walk over every job never met it
		}
		if err != nil {
			return true, err
		}
		if jobIsLive(job.State) {
			return false, nil // counted by the first pass
		}
		return count(id, job)
	})
	return out, err
}

// nashCovered is OpenJob's deterrence guard: whether some miner the draw could take, by the draw's own
// candidacy (committee.go::drawEligibleAt) at the freeze the job will get (pool_freeze.go::frozenPoolAnchor),
// covers this fee over the jobs it holds open (coversJob). A miner registered after that freeze, not
// vital or present at it, or not serving the job's models `jm`, could answer for nothing on this job. Open fees that cannot be read cover nothing.
func (k Keeper) nashCovered(ctx context.Context, p types.Params, fee uint64, jm jobModels) bool {
	now := blockUnix(ctx)
	freeze := frozenPoolAnchor(sdk.UnwrapSDKContext(ctx).BlockHeight())
	open, err := k.openJobFees(ctx, "")
	if err != nil {
		return false
	}
	covered := false
	_ = k.Miner.Walk(ctx, nil, func(key string, m types.Miner) (bool, error) {
		if k.drawEligibleAt(ctx, "", key, m, freeze, jm, p, now) && k.coversJob(ctx, key, m, p, open[key], fee, now) {
			covered = true
			return true, nil
		}
		return false, nil
	})
	return covered
}

// newcomerAuditBps is the audit probability a newcomer's job is sampled at, or 0 for the ordinary
// rate, on the params stored. audit_sampling.go reads it through newcomerAuditBpsOf, on the params in hand.
func (k Keeper) newcomerAuditBps(ctx context.Context, minerID string) uint64 {
	p, err := k.Params.Get(ctx)
	if err != nil {
		return 0
	}
	return k.newcomerAuditBpsOf(ctx, p, minerID, blockUnix(ctx))
}

// newcomerAuditBpsOf is stake.newcomer_audit_bps while the miner is a newcomer (isNewcomer), else 0. It does
// not read welcomeRevoked: a conviction takes the newcomer's privileges away, never the audit it owes.
func (k Keeper) newcomerAuditBpsOf(ctx context.Context, p types.Params, minerID string, now int64) uint64 {
	sp := p.StakeOrZero()
	if sp.NewcomerAuditBps == 0 || !k.isNewcomer(ctx, minerID, sp, now) {
		return 0
	}
	return sp.NewcomerAuditBps
}

// heldPayShare is the part of a pay that the open phase holds back, for a miner the phase welcomes
// (openPhaseWelcomes: its own stake below min_stake, the stake the phase waives): open_phase.held_pay_bps
// of the pay, rounded down, 0 outside the phase and for any other miner. The criterion is the welcome's, so
// the required stake, 0 throughout the phase on the launch schedule (R189), does not let a miner with no
// stake escape it. The held pay stands for the stake a slash cannot take; held_pay.go::payMinerShare applies
// it at every pay. It does not read welcomeRevoked: the held share is a restriction, and a conviction removes
// privileges only (welcomeOf). A convicted miner still below min_stake during the phase has as little stake for
// a slash to take as before, so half its pay stays held, now forfeit to its next conviction.
func (k Keeper) heldPayShare(p types.Params, m types.Miner, pay uint64, now int64) uint64 {
	return heldShareFor(p, m.Stake, pay, now, p.MinStake)
}

// heldShareFor is open_phase.held_pay_bps of a pay, rounded down, for an identity the phase welcomes on its
// stake for a role whose minimum is roleMin (openPhaseWelcomesFor), else 0: heldPayShare for a job pay,
// judgeHeldShare for a seat pay. It does not read the withholding (welcomeWithheldFor): the held share is a
// restriction, and a stake below the required stake of the moment holds as much as one above it.
func heldShareFor(p types.Params, stake, pay uint64, now int64, roleMin uint64) uint64 {
	o := p.OpenPhaseOrZero()
	if !openPhaseWelcomesFor(p, stake, now, roleMin) || o.HeldPayBps == 0 {
		return 0
	}
	hi, lo := bits.Mul64(pay, o.HeldPayBps)
	q, _ := bits.Div64(hi, lo, 10000) // hi < 10000 since HeldPayBps <= 10000
	return q
}

// clearStakeState forgets the stake mark, the registration time and the admission into the welcome of a miner
// that leaves, by exit or eviction. Its queue entries stay: they are coins owed to its creator, and slashable until paid. Its
// WelcomeRevoked entries stay too: the id derives from the creator's address, so an exit followed by a new
// registration would otherwise give a convicted miner its welcome back (welcomeRevoked).
func (k Keeper) clearStakeState(ctx context.Context, minerID string) {
	_ = k.StakeLow.Remove(ctx, minerID)
	_ = k.MinerRegisteredTime.Remove(ctx, minerID)
	_ = k.PresenceChecksPassed.Remove(ctx, minerID) // R169: a re-registered id starts its count again
	_ = k.WelcomeAdmitted.Remove(ctx, minerID)      // a re-registered id passes the cap again
}

// setSeats writes a seat-bearing committee with each juror's weight fixed at its seating, the one write
// of miner_vitality.go::anchorCommittee.
func (k Keeper) setSeats(ctx context.Context, key, members string) error {
	if err := k.AuditCommittee.Set(ctx, key, members); err != nil {
		return err
	}
	return k.recordSeatWeights(ctx, key, members)
}

// recordSeatWeights fixes each juror's weight at its seating, on the committee anchored under key
// (miner_vitality.go::anchorCommittee). The tallies read it, so a juror's later MsgAddStake does not
// weigh a vote already cast, and a vote cannot be bought back after the draw.
func (k Keeper) recordSeatWeights(ctx context.Context, key, members string) error {
	for _, mid := range strings.Split(members, ",") {
		if mid == "" {
			continue
		}
		m, err := k.Miner.Get(ctx, mid)
		if err != nil {
			continue // not a registered miner: its verdict does not count anyway
		}
		if err := k.SeatWeight.Set(ctx, collections.Join(key, mid), k.jurorWeightOf(ctx, mid, m)); err != nil {
			return err
		}
	}
	return nil
}

// seatWeight is a juror's weight in a tally on the committee anchored under key: the weight fixed at
// its seating, or its live jury weight when that is lower, so a slash, a withdrawal or a conviction after the
// draw still lowers it (jurorWeight: a conviction withdraws the welcome's weight). The block time does not: a
// seat the welcome weighed at its seating keeps the welcome's weight until its jury ends (seatedWelcomeWeight),
// so the ramp of the open phase and its end do not take the weight of a jury seated before them, which would
// leave it unable to conclude (antievasion.go::juryTally). A committee anchored before epoch 16 has no fixed
// weight and reads the live one; a fixed weight that cannot be read counts for nothing (rule of zero).
func (k Keeper) seatWeight(ctx context.Context, key, minerID string, m types.Miner) uint64 {
	live := k.jurorWeightOf(ctx, minerID, m)
	fixed, err := k.SeatWeight.Get(ctx, collections.Join(key, minerID))
	switch {
	case err == nil:
		return min(max(live, k.seatedWelcomeWeight(ctx, minerID, m, fixed)), fixed)
	case errors.Is(err, collections.ErrNotFound):
		return live
	default:
		return 0
	}
}

// seatedWelcomeWeight is the weight the welcome still gives a seat at its tally whatever the block time: the
// entry weight, or its own stake when higher, capped (jurorWeight), for a seat whose fixed weight is below the
// judge's minimum, which only the welcome gives (a juror at or above it, or seated out of the phase, holds the
// judge's minimum: juryStakeAllowed, judgeRequiredStake). It is 0 once a conviction withdrew the welcome
// (welcomeRevoked) or when the identity never entered it through the registration cap (welcomeAdmitted), and
// with params that cannot be read: those still lower the seat to its own stake. A vote that turns the open
// phase off during a jury leaves a welcomed seat its weight until the jury ends: the seating fixed it, and a seat
// seated out of the phase is already at the judge's minimum.
func (k Keeper) seatedWelcomeWeight(ctx context.Context, minerID string, m types.Miner, fixed uint64) uint64 {
	p, err := k.Params.Get(ctx)
	if err != nil || fixed >= judgeMinStake(p) {
		return 0
	}
	if k.welcomeRevoked(ctx, minerID) || !k.welcomeAdmitted(ctx, p, minerID, m.Creator, blockUnix(ctx)) {
		return 0
	}
	sp := p.StakeOrZero()
	return capWeight(max(m.Stake, sp.ZeroStakeDrawWeightUdndr), sp.JuryCapUdndr)
}

// removeSeats removes a seat-bearing committee and the weights fixed at its seating, the purge of
// miner_vitality.go::clearAuditCommittee. Errors are ignored there as for the seats themselves.
func (k Keeper) removeSeats(ctx context.Context, key string) {
	_ = k.AuditCommittee.Remove(ctx, key)
	var seats []collections.Pair[string, string]
	_ = k.SeatWeight.Walk(ctx, collections.NewPrefixedPairRange[string, string](key), func(p collections.Pair[string, string], _ uint64) (bool, error) {
		seats = append(seats, p)
		return false, nil
	})
	for _, p := range seats {
		_ = k.SeatWeight.Remove(ctx, p)
	}
}

// appendJuror is the hook both jury draws call for a candidate that passed their own filters
// (audit_committee.go, redo_committee.go): it applies the card rule and the juror's stake rule
// (juryStakeAllowed), then adds the candidate at its capped jury weight (jurorWeight). A candidate of no
// weight is not added: it would take a seat, and with it raise the seat bar of both outcomes
// (antievasion.go::auditRelativeBar), without any weight in the stake majority, so that seats of no weight
// could only keep a jury from concluding.
func (k Keeper) appendJuror(ctx context.Context, cands []minerWeight, key string, m types.Miner) []minerWeight {
	p, err := k.Params.Get(ctx)
	var w uint64
	if err == nil {
		now := blockUnix(ctx)
		if !k.cardAllows(ctx, m.Creator, p.CardProofOrZero().RequiredForJury, now) || !juryStakeAllowed(m.Stake, p, now) {
			return cands
		}
		w = k.jurorWeight(ctx, key, m, p, now)
	} else {
		w = capWeight(m.Stake, 0)
	}
	if w == 0 {
		return cands
	}
	return append(cands, minerWeight{id: key, stake: w})
}

// judgeHeldShare is the part of a judge's seat pay that the open phase holds back (R272 (3) and (6), R273 a): the
// rule of heldPayShare, read on the minimum of the identity's role (seatRoleMin). A judge whose own stake is below
// it during the phase has as little for a slash to take as a miner below min_stake, so open_phase.held_pay_bps of
// its seat pay, rounded down, waits in the unbonding queue as held pay owed to its payee (held_pay.go), forfeit to
// its next cheating conviction like any held pay (forfeitHeldPay).
func (k Keeper) judgeHeldShare(p types.Params, m types.Miner, pay uint64, now int64) uint64 {
	return heldShareFor(p, m.Stake, pay, now, seatRoleMin(p, m.Stake, now))
}

// seatRoleMin is the minimum of the role of a seated identity, read by its use since no role is stored: an
// identity the work draw can take, its stake at the miner's required stake of the moment or above
// (committee.go::drawEligibleAt), works and judges, and its minimum is min_stake, the minimum of both roles
// (R272 6); one the work draw cannot take judges alone, and its minimum is the judge's (judgeMinStake).
func seatRoleMin(p types.Params, stake uint64, now int64) uint64 {
	if stake >= requiredStake(p, now) {
		return p.MinStake
	}
	return judgeMinStake(p)
}
