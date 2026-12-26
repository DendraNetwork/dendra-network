package identity

import (
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"math"
	"strconv"
	"strings"
	"time"
)

// By default the kit keeps the miner's own stake at the stake the chain requires of its role,
// out of this machine's balance. The work draw leaves out an identity whose stake
// is under the stake required at the block (x/jobs/keeper/committee.go::drawEligibleAt): from day 30 the required
// stake rises each day, and a conviction can take a stake under it at any time. The chain pays this machine's key
// while the stake is under the role's minimum (Registrar.payoutAt), so the income of the welcome is what is staked.

// TopUpEvery is the period of the auto-stake task.
const TopUpEvery = time.Hour

// TopUpAhead is how far ahead a pass reads the stake it completes (the abuse review of the chain, C4): the required stake rises
// each second of the ramp, so a stake equal to the stake of the moment is out of the draws a minute later. A pass
// stakes what the chain will require TopUpAhead after the latest block, and while the welcome's ramp is ahead, what
// it will require TopUpAhead after the ramp starts: from the first day, as soon as the balance allows it, the stake of
// day 30 is ready before day 30. Many passes run within TopUpAhead, so that a pass that fails or a balance short for a
// while leaves time to complete the stake before the draw leaves the miner out.
const TopUpAhead = 48 * time.Hour

// The ways out of the draws a Shortfall says.
const (
	OutNow    = "now"    // the stake is under the stake the chain requires at the latest block: no work now
	OutBy     = "by"     // the stake holds now, and is under the stake the chain will require at By
	OutUnread = "unread" // the stake required at the latest block was not read
)

const addStakeMessage = "add-stake"

// Shortfall is what the last pass of the auto-stake left missing of the stake read ahead, for the state document's
// registration block (auto_stake_shortfall): the udndr missing, whether the miner is out of the draws now or before By,
// the time the stake was read for, and the start of the welcome's ramp when it is still ahead (0 otherwise).
type Shortfall struct {
	Missing    uint64 `json:"missing_udndr"`
	OutOfDraws string `json:"out_of_draws"`
	By         int64  `json:"by"`
	RampStart  int64  `json:"ramp_start"`
}

// FeeReserve is the part of the machine's balance the auto-stake never stakes: add-stake pays a fee
// (chaincli.WorkMessages does not exempt it), and so does each later message past the free quota.
const FeeReserve = 20000

// The states of one auto-stake pass, written to the registration block of the state document.
const (
	TopUpOff          = "off"            // auto-stake off, and the stake holds the required stake
	TopUpHeld         = "held"           // the stake holds what the chain requires until the next pass
	TopUpStaked       = "staked"         // an add-stake was sent and the record shows it
	TopUpUnfunded     = "unfunded"       // the machine's balance does not cover the stake missing (part of it may be added)
	TopUpCapped       = "capped"         // stake_max leaves nothing to add
	TopUpNotCreator   = "not_creator"    // another key created the miner: only it adds stake
	TopUpBelow        = "below_required" // auto-stake off, and the stake is under the required stake: no work
	TopUpNotRead      = "unread"         // the registry, the required stake or the balance was not read
	TopUpUnregistered = "unregistered"   // the miner is not in the registry yet
	TopUpRefused      = "refused"        // the add-stake was sent and the record does not show it
	TopUpPending      = "withdrawal_pending"
	TopUpAddPending   = "topup_pending" // an earlier add-stake has an unknown outcome
	TopUpPolicyUnread = "policy_unread" // the saved settings could not be read: nothing is staked until they are saved again
)

// StakeHold is the stake this machine's key works toward when it created the miner and the auto-stake runs (R278): the
// role's minimum, or stake_max when a number lower than it is set (stakeAuto false). Under it the chain pays this
// machine's key and the sweep keeps what is missing; at it the wallet is written as the payout. The one rule of the
// three (payoutAt, alignWhenDue, sweep_cli.go::sweepPlan).
func StakeHold(roleMin, stakeMax uint64, stakeAuto bool) uint64 {
	if stakeAuto {
		return roleMin
	}
	return min(roleMin, stakeMax)
}

// TopUp is one pass of the auto-stake: it reads the record and the stake the chain will require ahead (TopUpAhead,
// from the start of the welcome's ramp while it is ahead), and sends one add-stake of what is missing, within the
// balance less FeeReserve and within stake_max. A chosen target can raise the goal.
// Shortfall tracks the chain requirement even when the chosen target is higher.
func (r *Registrar) TopUp() string {
	r.Shortfall = nil
	unlock, err := LockStake(r.StakeDir)
	if err != nil {
		return TopUpNotRead
	}
	defer unlock()
	policy := r.stakePolicy()
	if policy.Mode == AutoStakeUnreadable {
		return r.said(TopUpPolicyUnread, "[daemon] "+r.ID+": auto-stake is paused: its saved settings could not be read, so no stake is added. Save the automatic staking settings again from the app (or run "+hostcmd.Miner("stake auto-stake minimum")+", with off or target and an amount in place of minimum) to resume.")
	}
	add := r.topUp
	if r.StakeDir != "" {
		add = readStakeAdd(r.StakeDir)
	}
	settledAt, pending := add.resolve(r.Chain, r.StakeDir, r.Addr)
	if pending {
		return r.sayTopUpPending(add)
	}
	r.topUp = nil
	if r.StakeDir == "" {
		r.stakeFloor = max(r.stakeFloor, settledAt)
		settledAt = r.stakeFloor
	}
	rec := RegistryAfterStakeAdd(r.Chain, r.ID, r.StakeDir, settledAt)
	switch rec.State {
	case RegistryAbsent:
		return TopUpUnregistered
	case RegistryUnread:
		logf(r.Log, "[daemon] %s: automatic staking is paused. %s", r.ID, rec.Why)
		return TopUpNotRead
	}
	now, ok := BlockTime(r.Chain)
	if !ok || rec.Stake < 0 {
		return TopUpNotRead
	}
	ahead := int64(TopUpAhead.Seconds())
	ramp, rampAhead := RampAhead(r.Chain, now)
	from := now
	if rampAhead && ramp <= math.MaxInt64-ahead {
		from = ramp
	} else {
		ramp = 0
	}
	if now > math.MaxInt64-ahead {
		return TopUpNotRead
	}
	at := from + ahead
	rs, ok := ReadRoleStakeAt(r.Chain, r.role(), at)
	if !ok {
		return TopUpNotRead
	}
	stake := uint64(rec.Stake)
	required := min(rs.Required, rs.RoleMin)
	if required > AutoStakeTargetCap {
		return TopUpNotRead
	}
	target := max(required, policy.Target)
	if stake >= target {
		if policy.Mode == AutoStakeOff {
			return r.said(TopUpOff, "")
		}
		return r.said(TopUpHeld, "")
	}
	missing := target - stake
	need := "the chain will require a stake of " + dndr(required) + " of a " + r.role() + " at " + utc(at)
	if target > required {
		need = "the chosen auto-stake target is " + dndr(target)
	}
	short := func(held uint64) string {
		if held >= required {
			return ""
		}
		return r.short(now, at, ramp, held, required)
	}
	if policy.Mode == AutoStakeOff {
		return r.said(TopUpBelow, "[daemon] "+r.ID+": "+need+", and this miner holds "+dndr(stake)+": "+short(stake)+" Auto-stake is off (auto_stake=off): add "+dndr(missing)+" yourself. "+hostcmd.Miner("stake add "+strconv.FormatUint(missing, 10))+" shows the plan, and --yes at its end sends it.")
	}
	if !strings.EqualFold(rec.Creator, r.Addr) {
		return r.said(TopUpNotCreator, "[daemon] "+r.ID+": "+need+", and this miner holds "+dndr(stake)+", but its creator is "+rec.Creator+", not this machine's key: only that key adds stake. On the computer that holds it, run `dendrad tx jobs add-stake "+r.ID+" "+strconv.FormatUint(missing, 10)+" --from <that key>` with the network options of the wallet guide. "+short(stake))
	}
	// An unconfirmed withdrawal is read back from the chain by its hash before the pause is judged: a proof lifts the pause.
	switch ResolveStakeWithdrawal(r.Chain, r.StakeDir) {
	case WithdrawalRecorded:
		logf(r.Log, "[daemon] %s: the chain shows the unconfirmed withdrawal executed: it is now in the withdrawal list and the pause follows its release time.", r.ID)
	case WithdrawalNotExecuted:
		logf(r.Log, "[daemon] %s: the chain shows the unconfirmed withdrawal failed: nothing was unbonded and the pause is lifted.", r.ID)
	}
	if StakeWithdrawalPending(r.StakeDir, now) {
		return r.said(TopUpPending, "[daemon] "+r.ID+": auto-stake is paused while a withdrawal is pending, its release time is unknown, or its send is not confirmed ("+hostcmd.Miner("stake clear-pause")+" reads it and lifts the pause on request). "+short(stake))
	}
	if !r.StakeAuto {
		if stake >= r.StakeMax {
			return r.said(TopUpCapped, "[daemon] "+r.ID+": "+need+", above stake_max "+dndr(r.StakeMax)+": nothing is added. "+short(stake)+" Raise stake_max to complete it. "+hostcmd.Option("--stake-max", strconv.FormatUint(target, 10))+" shows the plan, and --yes at its end applies it.")
		}
		missing = min(missing, r.StakeMax-stake)
	}
	b, ok := Balance(r.Chain, r.Addr)
	if !ok || b < 0 {
		return TopUpNotRead
	}
	if uint64(b) <= FeeReserve {
		return r.said(TopUpUnfunded, "[daemon] "+r.ID+": "+need+", and this miner holds "+dndr(stake)+"; this machine's key "+r.Addr+" holds "+dndr(b)+", less than the fees it keeps: nothing is added. "+short(stake)+" Its income, or a transfer to that address, completes the stake.")
	}
	amount := min(missing, uint64(b)-FeeReserve)
	add, err = BeginStakeAdd(r.Chain, r.StakeDir, r.Addr, amount)
	if err != nil {
		return r.said(TopUpNotRead, "[daemon] "+r.ID+": could not prepare the add-stake: "+err.Error()+". Nothing was sent.")
	}
	if r.StakeDir == "" {
		r.topUp = add
	}
	logf(r.Log, "[daemon] %s: auto-stake: %s, the miner holds %s: adding %s out of this machine's balance (%s).", r.ID, need, dndr(stake), dndr(amount), dndr(b))
	result := add.Send(r.Chain, r.StakeDir, addStakeMessage)
	clear := func() bool {
		if err := EndStakeAdd(r.StakeDir, result.Height); err != nil {
			logf(r.Log, "[daemon] %s: could not settle the add-stake marker: %v", r.ID, err)
			return false
		}
		if r.StakeDir == "" {
			r.stakeFloor = max(r.stakeFloor, result.Height)
		}
		r.topUp = nil
		return true
	}
	if result.Refused {
		clear()
		r.saidState = ""
		why := FirstLine(result.Output)
		if result.Err != nil {
			why = result.Err.Error()
		}
		logf(r.Log, "[daemon] %s: the add-stake was refused before inclusion (%s); the next pass reads the stake again.", r.ID, why)
		short(stake)
		return TopUpRefused
	}
	height := result.Height
	if height == 0 {
		short(stake)
		return r.sayTopUpPending(add)
	}
	if !result.Executed {
		if !clear() {
			return r.sayTopUpPending(add)
		}
		short(stake)
		logf(r.Log, "[daemon] %s: the add-stake failed at height %d; the next pass reads the stake again.", r.ID, height)
		return TopUpRefused
	}
	r.sleep(2 * time.Second)
	// Keep the marker while the latest view still lacks the add. Confirm at or beyond
	// inclusion before using the registry for payout or releasing the marker.
	after := Registry(r.Chain, r.ID)
	if after.State == RegistryPresent && after.Stake >= rec.Stake+int64(amount) {
		after = RegistryAfterStakeAdd(r.Chain, r.ID, r.StakeDir, max(height, settledAt))
	}
	if after.State == RegistryPresent && after.Stake >= rec.Stake+int64(amount) {
		if !clear() {
			return r.sayTopUpPending(add)
		}
		logf(r.Log, "[daemon] %s: auto-stake: the miner's stake is now %s.", r.ID, dndr(after.Stake))
		r.alignStakePayout(after, policy)
		// Short of the stake read for want of balance; up to stake_max is what was asked, and the next pass says it
		// capped.
		goal := target
		if !r.StakeAuto {
			goal = min(goal, r.StakeMax)
		}
		if held := uint64(after.Stake); held < goal {
			return r.said(TopUpUnfunded, "[daemon] "+r.ID+": "+need+"; this machine's balance covered "+dndr(amount)+" of it. "+short(held)+" Its income, or a transfer to "+r.Addr+", completes the stake.")
		}
		r.saidState = ""
		return TopUpStaked
	}
	r.saidState = ""
	logf(r.Log, "[daemon] %s: the add-stake was recorded at height %d, but the registry did not confirm the expected stake of %s. The next pass checks the transaction and reads the stake again.", r.ID, height, dndr(rec.Stake+int64(amount)))
	short(stake)
	return TopUpRefused
}

func (r *Registrar) sayTopUpPending(add *StakeAddition) string {
	return r.said(TopUpAddPending, "[daemon] "+r.ID+": automatic staking is paused. "+add.pauseReason(r.Chain, r.StakeDir))
}

// short keeps in Shortfall what a stake of held leaves missing of target, read for at, and answers the sentence the
// log says of it: the miner is out of the draws now when held is under the stake the chain requires at the latest
// block (now), and otherwise before at.
func (r *Registrar) short(now, at, ramp int64, held, target uint64) string {
	s := &Shortfall{Missing: target - held, OutOfDraws: OutUnread, By: at, RampStart: ramp}
	r.Shortfall = s
	line := "it leaves the work draws before " + utc(at) + " unless " + dndr(s.Missing) + " more is staked."
	if rs, ok := ReadRoleStakeAt(r.Chain, r.role(), now); !ok {
		line = "the stake required now was not read; it leaves the work draws before " + utc(at) + " at the latest unless " + dndr(s.Missing) + " more is staked."
	} else if held < rs.Required {
		s.OutOfDraws = OutNow
		line = "it is out of the work draws now, and receives no work until " + dndr(s.Missing) + " more is staked."
	} else {
		s.OutOfDraws = OutBy
	}
	if ramp > 0 {
		line += " The welcome's ramp starts at " + utc(ramp) + ": from the second after it the chain requires a stake that rises each second."
	}
	return line
}

// utc is a block time in the daemon's log.
func utc(t int64) string {
	return time.Unix(t, 0).UTC().Format("2006-01-02 15:04:05 UTC")
}

// said logs a change of state or a change in the reason an add is paused.
func (r *Registrar) said(state, line string) string {
	key := state
	if state == TopUpAddPending {
		key = line
	}
	if key != r.saidState {
		r.saidState = key
		if line != "" {
			logf(r.Log, "%s", line)
		}
	}
	return state
}
