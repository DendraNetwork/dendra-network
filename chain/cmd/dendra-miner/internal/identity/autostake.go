package identity

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// The auto-stake (R273, R275): once registered, the kit keeps the miner's own stake at the stake the chain requires of
// its role, out of this machine's balance, up to the role's minimum. The work draw leaves out an identity whose stake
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
// balance less FeeReserve and within stake_max, never past the role's minimum. With AutoStake off it sends nothing.
// What stays missing is kept in Shortfall and said once per change of state: how much, and whether the miner is out
// of the draws now or will be before the time read.
func (r *Registrar) TopUp() string {
	r.Shortfall = nil
	rec := Registry(r.Chain, r.ID)
	switch rec.State {
	case RegistryAbsent:
		return TopUpUnregistered
	case RegistryUnread:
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
	target := min(rs.Required, rs.RoleMin)
	if stake >= target {
		if !r.AutoStake {
			return r.said(TopUpOff, "")
		}
		return r.said(TopUpHeld, "")
	}
	missing := target - stake
	need := "the chain will require a stake of " + dndr(target) + " of a " + r.role() + " at " + utc(at)
	if !r.AutoStake {
		return r.said(TopUpBelow, "[daemon] "+r.ID+": "+need+", and this miner holds "+dndr(stake)+": "+r.short(now, at, ramp, stake, target)+" Auto-stake is off (auto_stake=off): add "+dndr(missing)+" yourself (dendrad tx jobs add-stake "+r.ID+" "+strconv.FormatUint(missing, 10)+" --from <the miner's creator>).")
	}
	if !strings.EqualFold(rec.Creator, r.Addr) {
		return r.said(TopUpNotCreator, "[daemon] "+r.ID+": "+need+", and this miner holds "+dndr(stake)+", but its creator is "+rec.Creator+", not this machine's key: only that key adds stake (dendrad tx jobs add-stake "+r.ID+" "+strconv.FormatUint(missing, 10)+" --from <that key>). "+r.short(now, at, ramp, stake, target))
	}
	if !r.StakeAuto {
		if stake >= r.StakeMax {
			return r.said(TopUpCapped, "[daemon] "+r.ID+": "+need+", above stake_max "+dndr(r.StakeMax)+": nothing is added. "+r.short(now, at, ramp, stake, target)+" Raise stake_max (install.sh --stake-max) to complete it.")
		}
		missing = min(missing, r.StakeMax-stake)
	}
	b, ok := Balance(r.Chain, r.Addr)
	if !ok || b < 0 {
		return TopUpNotRead
	}
	if uint64(b) <= FeeReserve {
		return r.said(TopUpUnfunded, "[daemon] "+r.ID+": "+need+", and this miner holds "+dndr(stake)+"; this machine's key "+r.Addr+" holds "+dndr(b)+", less than the fees it keeps: nothing is added. "+r.short(now, at, ramp, stake, target)+" Its income, or a transfer to that address, completes the stake.")
	}
	amount := min(missing, uint64(b)-FeeReserve)
	logf(r.Log, "[daemon] %s: auto-stake: %s, the miner holds %s: adding %s out of this machine's balance (%s).", r.ID, need, dndr(stake), dndr(amount), dndr(b))
	out, err := r.Chain.Tx("add-stake", []string{r.ID, strconv.FormatUint(amount, 10)}, nil)
	if err != nil {
		r.saidState = ""
		logf(r.Log, "[daemon] %s: the add-stake was not sent (%v); the next pass tries again.", r.ID, err)
		r.short(now, at, ramp, stake, target)
		return TopUpRefused
	}
	r.Chain.Fate(out)
	r.sleep(2 * time.Second)
	after := Registry(r.Chain, r.ID)
	if after.State == RegistryPresent && after.Stake >= rec.Stake+int64(amount) {
		logf(r.Log, "[daemon] %s: auto-stake: the miner's stake is now %s.", r.ID, dndr(after.Stake))
		r.alignWhenDue(after)
		// Short of the stake read for want of balance; up to stake_max is what was asked, and the next pass says it
		// capped.
		goal := target
		if !r.StakeAuto {
			goal = min(goal, r.StakeMax)
		}
		if held := uint64(after.Stake); held < goal {
			return r.said(TopUpUnfunded, "[daemon] "+r.ID+": "+need+"; this machine's balance covered "+dndr(amount)+" of it. "+r.short(now, at, ramp, held, target)+" Its income, or a transfer to "+r.Addr+", completes the stake.")
		}
		r.saidState = ""
		return TopUpStaked
	}
	r.saidState = ""
	logf(r.Log, "[daemon] %s: stake not added -- the record still shows %s (%s); the next pass tries again.", r.ID, dndr(stake), FirstLine(out))
	r.short(now, at, ramp, stake, target)
	return TopUpRefused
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

// said prints line once per change of state, and answers the state.
func (r *Registrar) said(state, line string) string {
	if state != r.saidState {
		r.saidState = state
		if line != "" {
			logf(r.Log, "%s", line)
		}
	}
	return state
}
