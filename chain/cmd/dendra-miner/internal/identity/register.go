package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/account"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
)

// The registration states (miner.py::`REGISTERED`, `DEFERRED`, `REFUSED`, `UNREAD`).
const (
	Registered = "registered"
	Deferred   = "deferred"
	Refused    = "refused"
	Unread     = "unread"
)

// RegisterRetry is the pause before the next registration attempt (miner.py::REGISTER_RETRY_S, the
// default 600 s of DENDRA_REGISTER_RETRY_S, a constant here as G73 section 1.3 says). Its cooldown factor
// served only the faucet, which the mainnet does not have.
const RegisterRetry = 600 * time.Second

// AccountPendingRetry is the pause after the account service sent its transfer and the node does not show the
// account yet.
const AccountPendingRetry = time.Minute

// Stake is the stake an owner's registration carries (ownertx.go): the chain's min_stake, never a guess, and only
// when 0 < stake <= stakeMax (B3 of the kit security audit, the zero rule: 0 < amt <= `CAP`). The self-registration
// carries the stake the chain requires of its role instead (ArrivalStake). "" is the reason when no stake can be sent.
func Stake(minStake int64, stakeMax uint64) (int64, string) {
	if minStake <= 0 {
		return 0, "stake_zero"
	}
	if uint64(minStake) > stakeMax {
		return 0, "stake_above_cap"
	}
	return minStake, ""
}

// Registrar makes the self-registration of one identity (miner.py::register_attempt and
// registration_step): this machine's key creates the miner and signs its work. It is never used in owner mode: the
// owner registers.
type Registrar struct {
	Chain    *chaincli.Chain
	ID, Addr string
	EncPub   string // the X25519 public key, anchored as the fifth argument
	VRFPub   string // anchored with --vrf-pubkey; "" sends none and says so once
	// Payout is the wallet the chain pays this miner's income to (the setting wallet, config.PayoutAddressWhy):
	// create-miner carries it as --payout-address, and a record that holds another one gets an update-miner that
	// writes it (AlignPayout). "" sends none, and the chain pays the operator, this machine's key. With AutoStake the
	// wallet is written once the miner's stake reaches its role's minimum: until then the chain pays this machine's
	// key, whose balance the kit stakes from.
	Payout string
	// StakeMax caps the stake a registration carries; StakeAuto caps it at the role's minimum read on the chain
	// instead (the setting stake_max auto, the default), so that the kit stakes what the chain asks and no more.
	StakeMax  uint64
	StakeAuto bool
	// AutoStake says the kit stakes the required stake of the day out of this machine's balance (the setting
	// auto_stake, install.sh --no-auto-stake turns it off).
	AutoStake bool
	StakeDir  string
	// Role is the role whose required stake the registration reads: RoleMiner, or RoleBoth for a miner that judges.
	// "" is RoleMiner.
	Role string
	// Accounts opens this machine's account when the chain has none (the network file's account_url). nil, or a
	// client with no URL, asks nothing: a testnet key is funded another way.
	Accounts *account.Client
	Log      io.Writer
	Sleep    func(time.Duration)
	Now      func() time.Time
	// Attest asks the card attestor (internal/cardattest.Client): a statement of this identity's card read on the
	// chain keeps a registration under min_stake out of the registration cap
	// (x/jobs/keeper/registration_cap.go::admitRegistration). It is asked before a registration under the role's
	// minimum; it changes nothing to the stake, which is the chain's required stake for everyone. nil, or an attestor
	// not configured, asks nothing.
	Attest Attester
	// Shortfall is what the last TopUp left missing of the stake read ahead, nil when the stake covers it or the pass
	// read nothing; the auto-stake task writes it to the state document.
	Shortfall *Shortfall

	vrfOmissionSaid bool
	// payeeSaid is the last payee AlignPayout named, so that a line is printed when it changes, not at each reading.
	payeeSaid      string
	nonCreatorSaid string
	// heldSaid is the stake below which the wallet was last said held, so that the line is printed once per change.
	heldSaid string
	// saidState is the last state of the auto-stake that was logged (TopUp).
	saidState  string
	stakeFloor uint64         // last settled add for callers without a stake directory
	topUp      *StakeAddition // pending top-up for callers without a stake directory
	// retryAt is the next attempt an answer named (the account service's daily cap); zero is RegisterRetry.
	retryAt          time.Time
	savedAccountWait RegistrationDoc
}

func (r *Registrar) sleep(d time.Duration) {
	if r.Sleep != nil {
		r.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (r *Registrar) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Registrar) role() string {
	if r.Role == "" {
		return RoleMiner
	}
	return r.Role
}

// Attempt is one registration attempt: (registered, ""), (unread, registry_unread | account_unread | params_unread),
// (deferred, account_daily_cap | account_unavailable | account_pending | stake_unfunded), (refused, chain_refused |
// stake_above_cap | account_bad_address). The account comes first: the chain refuses a registration from a key it has
// no account for, fee or no fee. The stake is the chain's required stake for the role at the time the transaction
// lands (ReadRoleStake), 0 during the welcome's first days.
func (r *Registrar) Attempt() (string, string) {
	r.retryAt = time.Time{}
	rec := Registry(r.Chain, r.ID)
	if rec.State == RegistryPresent {
		r.alignWhenDue(rec)
		return Registered, ""
	}
	if rec.State == RegistryUnread {
		return Unread, "registry_unread"
	}
	if st, why := r.openAccount(); st != "" {
		return st, why
	}
	rs, ok := ReadRoleStake(r.Chain, r.role(), LowStakeMargin)
	if !ok {
		logf(r.Log, "[daemon] %s: the stake the chain requires of a %s could not be read, so no registration was attempted; tried again at the next attempt.", r.ID, r.role())
		return Unread, "params_unread"
	}
	limit := r.StakeMax
	if r.StakeAuto {
		limit = rs.RoleMin
	}
	stake, why := ArrivalStake(rs.Required, limit)
	if why != "" {
		logf(r.Log, "[daemon] %s: the chain requires a stake of %s of a %s, above stake_max %s: no registration was attempted. Raise stake_max to register. "+hostcmd.Option("--stake-max", strconv.FormatUint(rs.Required, 10))+" shows the plan, and --yes at its end applies it.", r.ID, dndr(rs.Required), r.role(), dndr(limit))
		return Refused, why
	}
	if stake > 0 {
		if b, ok := Balance(r.Chain, r.Addr); ok && b < stake {
			logf(r.Log, "[daemon] %s: the chain requires a stake of %s to register a %s now, and this machine's key %s holds %s: no registration was attempted. Send the stake to that address to register.", r.ID, dndr(stake), r.role(), r.Addr, dndr(b))
			return Deferred, "stake_unfunded"
		}
	}
	if stake == 0 {
		logf(r.Log, "[daemon] %s: the chain requires no stake of a %s now (the welcome): registering at 0 DNDR.", r.ID, r.role())
	} else {
		logf(r.Log, "[daemon] %s: registering at the stake the chain requires of a %s now, %s.", r.ID, r.role(), dndr(stake))
	}
	if uint64(stake) < rs.RoleMin && r.Attest != nil && r.Attest.Configured() {
		r.Attest.Attest()
	}
	var flags []string
	if r.VRFPub != "" {
		flags = []string{"--vrf-pubkey", r.VRFPub}
	}
	if p := r.payoutAt(uint64(stake), rs.RoleMin); p != "" {
		flags = append(flags, "--payout-address", p)
	}
	for attempt := 0; attempt < 3; attempt++ {
		if Registry(r.Chain, r.ID).State == RegistryPresent {
			break
		}
		if r.VRFPub == "" && !r.vrfOmissionSaid {
			r.vrfOmissionSaid = true
			logf(r.Log, "[daemon] registering without a VRF key: the chain refuses availability proofs from a miner with no anchored vrf_pubkey.")
		}
		out, _ := r.Chain.Tx("create-miner", []string{r.ID, r.Addr, NoRegion, strconv.FormatInt(stake, 10), r.EncPub}, flags)
		r.Chain.Fate(out)
		r.sleep(2 * time.Second)
	}
	after := Registry(r.Chain, r.ID)
	if after.State == RegistryPresent {
		r.alignWhenDue(after)
		return Registered, ""
	}
	balance := "?"
	if b, ok := Balance(r.Chain, r.Addr); ok {
		balance = dndr(b)
	}
	logf(r.Log, "[daemon] ON-CHAIN REGISTRATION FAILED (stake %s, required of a %s %s, balance %s). This miner will receive no job until it is in the registry.", dndr(stake), r.role(), dndr(rs.Required), balance)
	if after.State == RegistryUnread {
		return Unread, "registry_unread"
	}
	return Refused, "chain_refused"
}

// openAccount makes sure the chain has an account for this machine's key before anything is signed with it: "" when
// it has one (or no service is configured), else the state and reason of the attempt, the next one at r.retryAt.
func (r *Registrar) openAccount() (string, string) {
	if !r.Accounts.Configured() {
		return "", ""
	}
	switch AccountOf(r.Chain, r.Addr) {
	case AccountPresent:
		return "", ""
	case AccountUnread:
		logf(r.Log, "[daemon] %s: whether the chain has an account for %s could not be read; tried again at the next attempt.", r.ID, r.Addr)
		return Unread, "account_unread"
	}
	logf(r.Log, "[daemon] %s: the chain has no account for this machine's key %s yet: asking the account service to open it.", r.ID, r.Addr)
	res := r.Accounts.Open(context.Background(), r.Addr)
	logf(r.Log, "[daemon] %s: %s.", r.ID, res.Line)
	r.retryAt = res.RetryAt
	switch res.State {
	case account.Opened, account.Exists:
		for i := 0; i < 5; i++ {
			if AccountOf(r.Chain, r.Addr) == AccountPresent {
				r.retryAt = time.Time{}
				return "", ""
			}
			r.sleep(2 * time.Second)
		}
		r.retryAt = r.now().Add(AccountPendingRetry)
		logf(r.Log, "[daemon] %s: the node does not show the account yet; registering in %d s.", r.ID, int(AccountPendingRetry.Seconds()))
		return Deferred, "account_pending"
	case account.DailyCap:
		return Deferred, "account_daily_cap"
	case account.BadAddress:
		return Refused, "account_bad_address"
	default:
		return Deferred, "account_unavailable"
	}
}

func (r *Registrar) stakePolicy() AutoStakePolicy {
	return ReadAutoStakePolicy(r.StakeDir).Effective(r.AutoStake)
}

// payoutAt leaves earnings on this machine's key while auto-stake still needs them.
func (r *Registrar) payoutAt(stake, roleMin uint64) string {
	if r.Payout == "" {
		return ""
	}
	policy := r.stakePolicy()
	if hold := policy.Hold(roleMin, r.StakeMax, r.StakeAuto); stake < hold {
		r.sayHeld(hold, policy.Mode)
		return ""
	}
	return r.Payout
}

func (r *Registrar) alignWhenDue(rec Registration) {
	unlock, err := LockStake(r.StakeDir)
	if err != nil {
		return
	}
	defer unlock()
	r.alignStakePayout(rec, r.stakePolicy())
}

// alignStakePayout keeps earnings on the machine while it funds a chosen target and restores the configured wallet
// when the target is met. A failed stake reading leaves the payee as it is.
func (r *Registrar) alignStakePayout(rec Registration, policy AutoStakePolicy) {
	if policy.Mode == AutoStakeTarget && !strings.EqualFold(rec.Creator, r.Addr) {
		r.sayPayee(rec)
		line := fmt.Sprintf("[daemon] %s: the chain pays %s and records %s as the creator. This machine's key %s cannot add stake toward the automatic target of %s. The creator can add stake from their own key or choose the wallet the chain pays.",
			r.ID, rec.Payee(), rec.Creator, r.Addr, dndr(policy.Target))
		if line != r.nonCreatorSaid {
			r.nonCreatorSaid = line
			logf(r.Log, "%s", line)
		}
		return
	}
	r.nonCreatorSaid = ""
	if policy.Mode != AutoStakeOff && r.Payout != "" {
		rs, ok := ReadRoleStake(r.Chain, r.role(), 0)
		if !ok {
			r.sayPayee(rec)
			return
		}
		if hold := policy.Hold(rs.RoleMin, r.StakeMax, r.StakeAuto); rec.Stake < 0 || uint64(rec.Stake) < hold {
			if rec.Stake >= 0 && policy.Mode == AutoStakeTarget && strings.EqualFold(rec.Payee(), r.Payout) &&
				!strings.EqualFold(r.Payout, r.Addr) && !StakeWithdrawalPending(r.StakeDir, rs.At) {
				r.alignPayout(rec, r.Addr)
				return
			}
			r.sayPayee(rec)
			r.sayHeld(hold, policy.Mode)
			return
		}
	}
	r.AlignPayout(rec)
}

// sayHeld says once per change why the wallet is not the payout yet. The default (minimum) line is the one the kit has
// always printed; a chosen target says it holds earnings up to the target.
func (r *Registrar) sayHeld(hold uint64, mode string) {
	if s := mode + strconv.FormatUint(hold, 10); s != r.heldSaid {
		r.heldSaid = s
		if mode == AutoStakeTarget {
			logf(r.Log, "[daemon] %s: automatic staking uses the earnings of this machine's key %s up to the chosen target of %s, then pays the wallet %s. The sweep keeps the stake still missing.", r.ID, r.Addr, dndr(hold), r.Payout)
			return
		}
		logf(r.Log, "[daemon] %s: the chain pays this machine's key %s until the miner's stake reaches %s, the minimum of a %s or stake_max when lower: the kit stakes the stake the chain requires each day out of that pay (auto-stake), then writes the wallet %s as the payout. Until then, "+hostcmd.Miner("sweep")+" moves to the wallet what the key holds beyond the stake still missing. The installer's option --no-auto-stake pays the wallet from the start and stakes nothing: "+hostcmd.Option("--no-auto-stake", "")+" shows the plan, and --yes at its end applies it.", r.ID, r.Addr, dndr(hold), r.role(), r.Payout)
	}
}

// RegistrationDoc is the registration block of the state document.
type RegistrationDoc struct {
	State   string `json:"state"`
	Reason  string `json:"reason"`
	RetryAt int64  `json:"retry_at"`
}

// RestoreAccountWait carries today's refusal across a restart of the same miner.
func (r *Registrar) RestoreAccountWait(path string, now time.Time) RegistrationDoc {
	r.savedAccountWait = RegistrationDoc{}
	doc, err := status.Read(path)
	if err != nil || r.ID == "" || r.Addr == "" || doc.WrittenAt.After(now) ||
		!account.NextUTCDay(doc.WrittenAt).Equal(account.NextUTCDay(now)) {
		return r.savedAccountWait
	}
	var miner struct{ ID, Address string }
	var registration RegistrationDoc
	if json.Unmarshal(doc.Blocks["identity"], &miner) == nil && miner.ID == r.ID && miner.Address == r.Addr &&
		json.Unmarshal(doc.Blocks["registration"], &registration) == nil && registration.State == Deferred &&
		registration.Reason == "account_daily_cap" && registration.RetryAt == account.NextUTCDay(now).Unix() {
		r.savedAccountWait = registration
	}
	return r.savedAccountWait
}

// Step is Attempt, and when the next one is due (miner.py::registration_step): the time an answer named (the
// account service's daily cap at 00:00 UTC), else RegisterRetry. A draining miner registers nothing: the registry is
// still read, a miner the chain records stays registered, and an absent one is deferred with the reason draining,
// retried as soon as the drain is gone.
func (r *Registrar) Step(now time.Time, draining bool) RegistrationDoc {
	if r.savedAccountWait.RetryAt > now.Unix() {
		return r.savedAccountWait
	}
	var st, why string
	if draining {
		r.retryAt = time.Time{}
		switch Registry(r.Chain, r.ID).State {
		case RegistryPresent:
			st, why = Registered, ""
		case RegistryUnread:
			st, why = Unread, "registry_unread"
		default:
			st, why = Deferred, "draining"
		}
	} else {
		st, why = r.Attempt()
	}
	var retry int64
	if st != Registered && why != "draining" {
		retry = now.Add(RegisterRetry).Unix()
		if !r.retryAt.IsZero() {
			retry = r.retryAt.Unix()
		}
	}
	return RegistrationDoc{State: st, Reason: why, RetryAt: retry}
}

// AllowsProof says whether an availability proof may be attempted after the registration reading
// (miner.py::registration_allows_proof): registered, or the registry not read.
func AllowsProof(d RegistrationDoc) bool {
	return d.State == Registered || (d.State == Unread && d.Reason == "registry_unread")
}

// NotRegisteredLine is the line a miner not registered yet prints (miner.py::not_registered_line).
func NotRegisteredLine(mid, reason string, delay time.Duration) string {
	if reason == "draining" {
		return fmt.Sprintf("[daemon] %s is not registered, and it is draining (the file drain in its key directory): no registration is attempted while that file is there. Removing it registers this miner again at the next pass. It receives no job until then.", mid)
	}
	if reason == "" {
		reason = "no reason given"
	}
	return fmt.Sprintf("[daemon] %s is not registered yet (%s); next attempt in %d s. It receives no job until then.", mid, reason, max(0, int64(delay.Seconds())))
}
