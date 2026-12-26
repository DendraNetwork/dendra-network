package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The `stake` verb is what the miner app's Stake page runs inside the miner's container (internal/minerapp):
//
//	stake read                    the stake figures the page shows, as one JSON document
//	stake add <udndr> [--yes]     add-stake from this machine's key, the creator of the miner
//	stake withdraw <udndr> [--yes] unbond-stake: the amount waits stake.unbonding_seconds, then the chain pays the creator
//
// Without --yes an add or a withdraw only says what it would do. Every answer is one JSON line (schema 1), whatever the
// outcome, so that the app shows the refusal in the page. The daemon never calls this file: add and withdraw are
// signed here, by the operator of the page, and nowhere else (stake_cli_test.go::TestStakeMessagesAreTheStakeVerbsOnly).
// Only the creator of the miner moves its stake (x/jobs/keeper/msg_server_stake.go::stakeOwner): a miner an owner
// wallet created is refused here, the owner signs it. Each amount is held to 0 < amount <= cap, the cap being what the
// balance or the stake allows (stakePlan), and an amount that is not read, or not digits, is refused.
func init() { verbs["stake"] = stakeCLI }

// stakeSchema is the version of the documents the verb prints.
const stakeSchema = 1

type stakeWithdrawal = identity.StakeWithdrawal

// stakeUnbonding is stake.unbonding_seconds and stake.max_unbonding_entries (x/jobs/types/params_stake.go).
type stakeUnbonding struct {
	Seconds, MaxEntries uint64
	Read                bool
}

// parseUnbonding reads `dendrad query jobs params --output json`. Both fields are never 0 on the chain, and the JSON
// omits a zero: an absent field is an unread one, never a number.
func parseUnbonding(out []byte) stakeUnbonding {
	d, err := wire.Parse(out)
	if err != nil {
		return stakeUnbonding{}
	}
	s := wire.Obj(wire.Obj(d["params"])["stake"])
	if s == nil {
		return stakeUnbonding{}
	}
	sec, ok1 := wire.ZeroUint(s, "unbonding_seconds")
	max, ok2 := wire.ZeroUint(s, "max_unbonding_entries")
	if !ok1 || !ok2 || sec == 0 || max == 0 {
		return stakeUnbonding{}
	}
	return stakeUnbonding{Seconds: sec, MaxEntries: max, Read: true}
}

// stakeInput is what one add or withdraw reads: the record, the stake the chain requires, the balance of the key
// that signs and the unbonding parameters, each with whether it was read.
type stakeInput struct {
	Op          string // "add" or "withdraw"
	Amount      uint64
	ID, Address string
	Record      identity.Registration
	Role        identity.RoleStake
	RoleRead    bool
	Balance     int64
	BalanceRead bool
	Unbonding   stakeUnbonding
	Queued      uint64 // withdrawals the journal still holds
	BlockTime   int64
	Policy      identity.AutoStakePolicy // the effective automatic staking settings: a withdrawal may lower them
}

// stakeDecision is the amount to send with the lines that say what it does, or the refusal and its exit code.
type stakeDecision struct {
	OK        bool
	Plan      string
	Warning   string
	Why       string
	Code      int
	CapAdd    uint64 // the most an add may carry: the balance less the fee reserve
	CapWithdr uint64 // the most a withdraw may carry: the stake
}

// stakeCaps are the two caps of 0 < amount <= cap: an add is held to the balance less identity.FeeReserve (the fee
// of the message and of the later ones stay on the key), a withdraw to the stake the record holds.
func stakeCaps(in stakeInput) (add, withdraw uint64) {
	if in.BalanceRead && in.Balance > int64(identity.FeeReserve) {
		add = uint64(in.Balance) - identity.FeeReserve
	}
	if in.Record.State == identity.RegistryPresent && in.Record.Stake > 0 {
		withdraw = uint64(in.Record.Stake)
	}
	return add, withdraw
}

// stakePlan decides one add or withdraw. A reading that failed is never a pass (exitUnproven), a setting or a rule
// that forbids it is exitRefused.
func stakePlan(in stakeInput) stakeDecision {
	add, withdraw := stakeCaps(in)
	refuse := func(code int, why string) stakeDecision {
		return stakeDecision{Why: why, Code: code, CapAdd: add, CapWithdr: withdraw}
	}
	if in.Op != "add" && in.Op != "withdraw" {
		return refuse(exitRefused, "the stake verb adds or withdraws")
	}
	switch in.Record.State {
	case identity.RegistryPresent:
	case identity.RegistryAbsent:
		return refuse(exitRefused, "the miner "+in.ID+" is not registered yet: it holds no stake to change")
	default:
		return refuse(exitUnproven, "the registry could not be read ("+in.Record.Why+"): nothing was sent")
	}
	if in.Record.Stake < 0 {
		return refuse(exitUnproven, "the miner's stake could not be read: nothing was sent")
	}
	if !strings.EqualFold(in.Record.Creator, in.Address) {
		return refuse(exitRefused, "Only the creator of the miner moves its stake. This machine did not create it. The owner wallet signs it. Check who can sign with "+hostcmd.Miner("stake read")+".")
	}
	if !in.BalanceRead || in.Balance < 0 {
		return refuse(exitUnproven, "the balance of this machine's key could not be read: nothing was sent")
	}
	if in.Amount == 0 {
		return refuse(exitRefused, "the amount must be above 0")
	}
	stake := uint64(in.Record.Stake)
	if in.Op == "add" {
		if in.Amount > add {
			if add == 0 {
				return refuse(exitRefused, fmt.Sprintf("this machine's key %s holds %s, no more than the %s of fees it keeps: nothing to add", in.Address, units.DNDR(uint64(in.Balance)), units.DNDR(identity.FeeReserve)))
			}
			return refuse(exitRefused, fmt.Sprintf("%s is more than this machine's key can add: %s, its balance of %s less the %s of fees it keeps", units.DNDR(in.Amount), units.DNDR(add), units.DNDR(uint64(in.Balance)), units.DNDR(identity.FeeReserve)))
		}
		if stake > math.MaxInt64-in.Amount {
			return refuse(exitUnproven, "the stake would be out of range: nothing was sent")
		}
		return stakeDecision{OK: true, CapAdd: add, CapWithdr: withdraw, Plan: fmt.Sprintf("add %s to the stake of %s, out of this machine's key %s: the stake goes from %s to %s", units.DNDR(in.Amount), in.ID, in.Address, units.DNDR(stake), units.DNDR(stake+in.Amount))}
	}
	if in.Amount > stake {
		return refuse(exitRefused, fmt.Sprintf("%s is more than the %s the miner stakes", units.DNDR(in.Amount), units.DNDR(stake)))
	}
	if uint64(in.Balance) < identity.FeeReserve {
		return refuse(exitRefused, fmt.Sprintf("this machine's key %s holds %s, less than the %s of fees a withdrawal needs: send it funds first", in.Address, units.DNDR(uint64(in.Balance)), units.DNDR(identity.FeeReserve)))
	}
	if !in.Unbonding.Read {
		return refuse(exitUnproven, "the unbonding delay (stake.unbonding_seconds) could not be read: nothing was sent")
	}
	if in.Queued >= in.Unbonding.MaxEntries {
		return refuse(exitRefused, fmt.Sprintf("this machine already sent %d withdrawals still waiting, the most the chain holds for a miner (stake.max_unbonding_entries)", in.Queued))
	}
	d := stakeDecision{OK: true, CapAdd: add, CapWithdr: withdraw}
	days := float64(in.Unbonding.Seconds) / 86400
	d.Plan = fmt.Sprintf("withdraw %s from the stake of %s: the stake goes from %s to %s at once, and the chain pays %s to this machine's key %s after %s, if no open obligation holds it longer; until then it stays slashable", units.DNDR(in.Amount), in.ID, units.DNDR(stake), units.DNDR(stake-in.Amount), units.DNDR(in.Amount), in.Address, strconv.FormatFloat(days, 'f', -1, 64)+" days")
	switch {
	case !in.RoleRead:
		d.Warning = "The stake the chain requires could not be read: check it before you withdraw."
	case stake-in.Amount < in.Role.Required:
		d.Warning = fmt.Sprintf("The stake left, %s, is under the %s the chain requires: the miner stops drawing work and juries until it is staked again.", units.DNDR(stake-in.Amount), units.DNDR(in.Role.Required))
	}
	// An operator's withdrawal is never staked again by the automatic staking: the plan says what changes.
	if _, says := identity.PolicyAfterWithdrawal(in.Policy, stake-in.Amount, in.Role.RoleMin, in.RoleRead); says != "" {
		d.Warning = strings.TrimSpace(d.Warning + " " + says)
	}
	return d
}

// stakeDoc is what `stake read` prints. A number the verb did not read is absent from the document and named in
// Unread: the page shows "?", never a zero.
type stakeDoc struct {
	Schema          int                       `json:"schema"`
	MinerID         string                    `json:"miner_id"`
	Registered      *bool                     `json:"registered,omitempty"`
	Creator         string                    `json:"creator,omitempty"`
	Address         string                    `json:"machine_address"`
	CanSign         bool                      `json:"can_sign"`
	Stake           *uint64                   `json:"stake_udndr,omitempty"`
	Required        *uint64                   `json:"required_udndr,omitempty"`
	RoleMin         *uint64                   `json:"role_min_udndr,omitempty"`
	RequiredAt      int64                     `json:"required_at,omitempty"`
	RequiredFrom    string                    `json:"required_source,omitempty"`
	Balance         *uint64                   `json:"balance_udndr,omitempty"`
	FeeReserve      uint64                    `json:"fee_reserve_udndr"`
	AddCap          uint64                    `json:"add_cap_udndr"`
	WithdrawCap     uint64                    `json:"withdraw_cap_udndr"`
	UnbondingSecs   uint64                    `json:"unbonding_seconds,omitempty"`
	MaxEntries      uint64                    `json:"max_unbonding_entries,omitempty"`
	Withdrawals     []stakeWithdrawal         `json:"withdrawals"`
	Unread          []string                  `json:"unread"`
	AutoStake       *identity.AutoStakePolicy `json:"auto_stake,omitempty"`
	AutoStakePaused bool                      `json:"auto_stake_paused,omitempty"`
	StakeAddPending bool                      `json:"auto_stake_add_pending,omitempty"`
	StakeReadError  string                    `json:"stake_read_error,omitempty"`
}

// stakeReply is the one line every add and withdraw prints.
type stakeReply struct {
	Schema  int    `json:"schema"`
	OK      bool   `json:"ok"`
	Sent    bool   `json:"sent"`
	Plan    string `json:"plan,omitempty"`
	Warning string `json:"warning,omitempty"`
	Result  string `json:"result,omitempty"`
	Why     string `json:"why,omitempty"`
	// Unknown is true when the transaction reached the broadcast and the chain did not prove its fate: it may be in a
	// block, so the caller must read the stake again before it sends again.
	Unknown bool `json:"unknown,omitempty"`
}

func stakeCLI(args []string) int {
	usage := func() int {
		fmt.Fprintln(os.Stderr, "usage: dendra-miner stake read | add <udndr> [--yes] | withdraw <udndr> [--yes] | auto-stake minimum|off|target <udndr> | clear-pause [--yes] [--keydir D]")
		return exitRefused
	}
	if len(args) == 0 {
		return usage()
	}
	op := args[0]
	flags := flag.NewFlagSet("dendra-miner stake", flag.ContinueOnError)
	keydir := flags.String("keydir", identity.DefaultKeyDir, "identity keys directory")
	yes := flags.Bool("yes", false, "send the transaction the plan shows")
	rest := args[1:]
	var amountText string
	var policyArgs []string
	switch op {
	case "add", "withdraw":
		if len(rest) == 0 {
			return usage()
		}
		amountText, rest = rest[0], rest[1:]
	case "auto-stake":
		if len(rest) == 0 {
			return usage()
		}
		n := 1
		if rest[0] == identity.AutoStakeTarget && len(rest) > 1 {
			n++
		}
		policyArgs, rest = rest[:n], rest[n:]
	case "read", "clear-pause":
	default:
		return usage()
	}
	if flags.Parse(rest) != nil || flags.NArg() != 0 || (*yes && (op == "read" || op == "auto-stake")) {
		return usage()
	}
	s, err := config.Load(settingsForVerbs)
	if err != nil {
		return stakeRefused(os.Stdout, exitRefused, err.Error())
	}
	runner, err := chaincli.NewRunner()
	if err != nil {
		return stakeRefused(os.Stdout, exitRefused, err.Error())
	}
	chaincli.Use(runner)
	mid := identity.ResolvedIdentity(*keydir)
	if mid == "" {
		return stakeRefused(os.Stdout, exitRefused, "no identity is resolved in "+*keydir+": the miner has not started on this machine yet")
	}
	kr, err := identity.OpenKeyring(identity.KeyringDirFor(*keydir))
	if err != nil {
		return stakeRefused(os.Stdout, exitRefused, "keyring: "+err.Error())
	}
	st, addr := kr.ReadKey(mid)
	if st != identity.KeyPresent {
		return stakeRefused(os.Stdout, exitRefused, "the key "+mid+" is not readable")
	}
	pass := ""
	if kr.Backend == identity.BackendFile {
		pass = kr.Pass
	}
	c := &chaincli.Chain{Node: os.Getenv(config.NodeEnv), ChainID: os.Getenv(config.ChainIDEnv), ID: mid, KeyDir: kr.Dir, Backend: kr.Backend, Pass: pass}
	if op == "read" {
		return stakeRead(c, addr, s, *keydir, os.Stdout)
	}
	if op == "auto-stake" {
		return saveStakePolicy(c, addr, *keydir, policyArgs, os.Stdout)
	}
	if op == "clear-pause" {
		return stakeClearPause(c, addr, s, *keydir, *yes, os.Stdout)
	}
	amount, ok := parseStakeAmount(amountText)
	if !ok {
		return stakeRefused(os.Stdout, exitRefused, "the amount is not a whole number of udndr")
	}
	return stakeSend(c, addr, s, *keydir, op, amount, *yes, os.Stdout)
}

// stakeClearPause settles an unconfirmed add or withdrawal from the chain. For a withdrawal whose outcome
// remains unknown, it shows the stake before and now and requires --yes and a readable stake to lift the pause.
func stakeClearPause(c *chaincli.Chain, addr string, s *config.Settings, keydir string, yes bool, w io.Writer) int {
	refuse := func(why string) int { return stakeRefused(w, exitRefused, why) }
	var addNote string
	say := func(r stakeReply) int {
		r.Result = strings.TrimSpace(addNote + " " + r.Result)
		r.Schema = stakeSchema
		if json.NewEncoder(w).Encode(r) != nil {
			return exitFailed
		}
		return exitStopped
	}
	unlock, err := identity.LockStake(keydir)
	if err != nil {
		return refuse(err.Error())
	}
	defer unlock()
	rec := identity.RegistryAfterStakeAdd(c, c.ID, keydir, 0)
	if rec.State == identity.RegistryUnread {
		return refuse(rec.Why)
	}
	if rec.State != identity.RegistryPresent || rec.Creator == "" || !strings.EqualFold(rec.Creator, addr) {
		return refuse("the registry must show that this machine's key created the miner")
	}
	settledAt, pending := identity.ResolveStakeAdd(c, keydir, addr)
	if settledAt > 0 && !pending {
		addNote = "The chain shows the earlier add-stake can no longer land. Its pause is lifted."
	}
	if pending {
		addNote = identity.StakeAddPauseReason(c, keydir)
	}
	m, exists, readable := identity.ReadWithdrawalMarker(keydir)
	if !exists {
		if pending {
			return refuse(addNote)
		}
		if addNote != "" {
			return say(stakeReply{OK: true})
		}
		if err := identity.RequireStakeAddFloor(keydir); err != nil {
			return refuse(err.Error())
		}
		return say(stakeReply{OK: true, Result: "No unconfirmed stake transaction is recorded on this machine."})
	}
	switch identity.ResolveStakeWithdrawal(c, keydir) {
	case identity.WithdrawalRecorded:
		return say(stakeReply{OK: true, Result: "The chain shows the withdrawal executed. It is in the withdrawal list now, and automatic staking follows its release time."})
	case identity.WithdrawalNotExecuted:
		return say(stakeReply{OK: true, Result: "The chain shows the withdrawal failed, so nothing was unbonded. The pause is lifted."})
	}
	var seen []string
	if readable {
		seen = append(seen, "The unconfirmed withdrawal asked for "+units.DNDR(m.Amount)+".")
		if m.BeforeRead {
			seen = append(seen, "The stake before it was "+units.DNDR(m.Before)+".")
		}
		if m.Tx != "" {
			seen = append(seen, "Its transaction "+m.Tx+" could not be settled from the chain: it was not returned (not in a block yet, not found, or the node did not answer), or the withdrawal list of this machine could not be read or written.")
		} else {
			seen = append(seen, "No transaction hash was recorded, so the chain cannot be asked about it.")
		}
	} else {
		seen = append(seen, "The marker on this machine has no readable content, so the chain cannot be asked about it.")
	}
	if rec.Stake >= 0 {
		now := uint64(rec.Stake)
		seen = append(seen, "The stake on the chain now is "+units.DNDR(now)+".")
		if readable && m.BeforeRead {
			switch {
			case m.Before >= m.Amount && now == m.Before-m.Amount:
				seen = append(seen, "It is lower by that amount: the withdrawal looks recorded.")
			case now == m.Before:
				seen = append(seen, "It is unchanged: the withdrawal looks not recorded.")
			default:
				seen = append(seen, "It differs from the stake before by another amount.")
			}
		}
	} else {
		seen = append(seen, "The stake on the chain now could not be read.")
	}
	plan := strings.Join(seen, " ")
	warning := "Lifting the pause resumes automatic staking."
	// Whatever the withdrawal was, the funds it frees are never staked again: the settings take the stake read.
	var next identity.AutoStakePolicy
	says := ""
	if rec.Stake >= 0 {
		role, roleRead := identity.ReadRoleStake(c, registrationRole(s), 0)
		next, says = identity.PolicyAfterWithdrawal(identity.ReadAutoStakePolicy(keydir).Effective(s.AutoStake), uint64(rec.Stake), role.RoleMin, roleRead)
		if says != "" {
			warning += " " + says
		}
	}
	if !yes {
		return say(stakeReply{OK: true, Plan: plan, Warning: warning})
	}
	if rec.Stake < 0 {
		return refuse("the stake could not be read, so nothing was lifted: " + plan)
	}
	if says != "" {
		if err := identity.WriteAutoStakePolicy(keydir, next); err != nil {
			return refuse("the automatic staking settings could not be lowered, so nothing was lifted: " + err.Error())
		}
	}
	if err := identity.EndStakeWithdrawal(keydir); err != nil {
		return refuse("the pause could not be lifted: " + err.Error())
	}
	return say(stakeReply{OK: true, Plan: plan, Warning: warning, Result: "The pause is lifted."})
}

func saveStakePolicy(c *chaincli.Chain, addr, keydir string, args []string, w io.Writer) int {
	refuse := func(why string) int { return stakeRefused(w, exitRefused, why) }
	if len(args) == 0 || len(args) > 2 {
		return refuse("invalid automatic staking settings")
	}
	p := identity.AutoStakePolicy{Mode: args[0]}
	if p.Mode == identity.AutoStakeTarget && len(args) == 2 {
		p.Target, _ = parseStakeAmount(args[1])
	} else if len(args) != 1 {
		return refuse("only the chosen target mode takes an amount")
	}
	if !p.Valid() {
		return refuse("choose minimum, off, or a target above zero and at most " + units.DNDR(identity.AutoStakeTargetCap))
	}
	unlock, err := identity.LockStake(keydir)
	if err != nil {
		return refuse(err.Error())
	}
	defer unlock()
	rec := identity.Registry(c, c.ID)
	if rec.State != identity.RegistryPresent || rec.Creator == "" || !strings.EqualFold(rec.Creator, addr) {
		return refuse("the registry must show that this machine's key created the miner")
	}
	if err := identity.WriteAutoStakePolicy(keydir, p); err != nil {
		return refuse("the automatic staking settings could not be saved: " + err.Error())
	}
	if err := json.NewEncoder(w).Encode(stakeReply{Schema: stakeSchema, OK: true, Result: "Automatic staking saved."}); err != nil {
		return exitFailed
	}
	return exitStopped
}

// parseStakeAmount reads an amount of udndr in its canonical decimal text: no sign, no leading zero, within a uint64.
func parseStakeAmount(text string) (uint64, bool) {
	n, err := strconv.ParseUint(text, 10, 64)
	if err != nil || text != strconv.FormatUint(n, 10) {
		return 0, false
	}
	return n, true
}

// stakeBudget bounds one send of the verb, readings included (chaincli.StakeSendBudget); a variable so a bench can
// shorten it. stakeExit ends the process when the budget runs out.
var (
	stakeBudget = chaincli.StakeSendBudget
	stakeExit   = os.Exit
)

// sendWatch writes the one answer of a send. When the budget runs out first it answers for the send, says whether
// the broadcast had begun, and ends the process; the send's own answer, if it comes later, is not printed.
type sendWatch struct {
	mu        sync.Mutex
	w         io.Writer
	answered  bool
	broadcast atomic.Bool
	timer     *time.Timer
}

// newSendWatch starts the budget; a budget of zero or less starts none.
func newSendWatch(w io.Writer, budget time.Duration) *sendWatch {
	s := &sendWatch{w: w}
	if budget > 0 {
		s.timer = time.AfterFunc(budget, s.expire)
	}
	return s
}

func (s *sendWatch) stop() {
	if s.timer != nil {
		s.timer.Stop()
	}
}

// answer prints r once; it reports false when an answer was already printed.
func (s *sendWatch) answer(r stakeReply) (printed, encoded bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answered {
		return false, false
	}
	s.answered = true
	r.Schema = stakeSchema
	return true, json.NewEncoder(s.w).Encode(r) == nil
}

func (s *sendWatch) expire() {
	r := stakeReply{Why: "nothing was sent: the chain did not answer in time"}
	if s.broadcast.Load() {
		r = stakeReply{Unknown: true, Why: "the transaction may have been sent: the chain did not answer in time; read the stake again before you send it again"}
	}
	if printed, _ := s.answer(r); printed {
		stakeExit(exitFailed)
	}
}

func stakeRefused(w io.Writer, code int, why string) int {
	_ = json.NewEncoder(w).Encode(stakeReply{Schema: stakeSchema, Why: why})
	return code
}

// stakeReadings reads what a plan and a document need: the record, the role's stake, the balance of addr and the
// unbonding parameters.
func stakeReadings(c *chaincli.Chain, addr string, s *config.Settings, keydir string, height uint64) (stakeInput, []stakeWithdrawal) {
	in := stakeInput{ID: c.ID, Address: addr}
	in.Record = identity.RegistryAfterStakeAdd(c, c.ID, keydir, height)
	in.Policy = identity.ReadAutoStakePolicy(keydir).Effective(s.AutoStake)
	in.Role, in.RoleRead = identity.ReadRoleStake(c, registrationRole(s), 0)
	in.Balance, in.BalanceRead = identity.Balance(c, addr)
	if out, _, err := chaincli.Command("", append(append([]string{"query", "jobs", "params", "--output", "json"}, c.NodeFlags()...), "--")...); err == nil {
		in.Unbonding = parseUnbonding([]byte(out))
	}
	journal := readStakeJournal(keydir)
	now, _ := identity.BlockTime(c)
	in.BlockTime = now
	for _, e := range journal {
		// An entry whose time has passed is paid (or held by an open obligation, which only the chain knows): it no
		// longer counts toward the entries the queue holds for this miner, which the plan checks.
		if now == 0 || e.Completes == 0 || e.Completes > now {
			in.Queued++
		}
	}
	return in, journal
}

func stakeRead(c *chaincli.Chain, addr string, s *config.Settings, keydir string, w io.Writer) int {
	in, journal := stakeReadings(c, addr, s, keydir, 0)
	doc := stakeDoc{Schema: stakeSchema, MinerID: c.ID, Address: addr, FeeReserve: identity.FeeReserve, Withdrawals: journal, Unread: []string{}}
	if doc.Withdrawals == nil {
		doc.Withdrawals = []stakeWithdrawal{}
	}
	switch in.Record.State {
	case identity.RegistryPresent:
		reg := true
		doc.Registered = &reg
		doc.Creator = in.Record.Creator
		doc.CanSign = strings.EqualFold(in.Record.Creator, addr)
		if in.Record.Stake >= 0 {
			v := uint64(in.Record.Stake)
			doc.Stake = &v
		} else {
			doc.Unread = append(doc.Unread, "stake")
		}
	case identity.RegistryAbsent:
		reg := false
		doc.Registered = &reg
	default:
		doc.Unread = append(doc.Unread, "registration")
		doc.StakeReadError = in.Record.Why
	}
	if in.RoleRead {
		r, m := in.Role.Required, in.Role.RoleMin
		doc.Required, doc.RoleMin, doc.RequiredAt, doc.RequiredFrom = &r, &m, in.Role.At, in.Role.Source
	} else {
		doc.Unread = append(doc.Unread, "required")
	}
	if in.BalanceRead && in.Balance >= 0 {
		b := uint64(in.Balance)
		doc.Balance = &b
	} else {
		doc.Unread = append(doc.Unread, "balance")
	}
	if in.Unbonding.Read {
		doc.UnbondingSecs, doc.MaxEntries = in.Unbonding.Seconds, in.Unbonding.MaxEntries
	} else {
		doc.Unread = append(doc.Unread, "unbonding")
	}
	doc.StakeAddPending = identity.StakeAddPending(keydir)
	doc.AutoStakePaused = in.Record.State == identity.RegistryUnread || doc.StakeAddPending || identity.StakeWithdrawalPending(keydir, in.BlockTime)
	if doc.CanSign {
		doc.AddCap, doc.WithdrawCap = stakeCaps(in)
		policy := identity.ReadAutoStakePolicy(keydir).Effective(s.AutoStake)
		doc.AutoStake = &policy
	}
	if json.NewEncoder(w).Encode(doc) != nil {
		return exitFailed
	}
	return exitStopped
}

// stakeSend is one add or withdraw of the identity c.ID, whose key is addr: the readings, the plan, and with yes the
// transaction, then the proof that the chain recorded it.
func stakeSend(c *chaincli.Chain, addr string, s *config.Settings, keydir, op string, amount uint64, yes bool, w io.Writer) int {
	var settledAt uint64
	if yes {
		unlock, err := identity.LockStake(keydir)
		if err != nil {
			return stakeRefused(w, exitRefused, err.Error())
		}
		defer unlock()
		if op == "add" {
			var pending bool
			settledAt, pending = identity.ResolveStakeAdd(c, keydir, addr)
			if pending {
				return stakeRefused(w, exitRefused, identity.StakeAddPauseReason(c, keydir))
			}
		}
		// An unconfirmed earlier withdrawal is read back from the chain first: only a proof lifts its marker.
		identity.ResolveStakeWithdrawal(c, keydir)
	}
	in, journal := stakeReadings(c, addr, s, keydir, settledAt)
	in.Op, in.Amount = op, amount
	d := stakePlan(in)
	budget := time.Duration(0)
	if yes {
		budget = stakeBudget
	}
	watch := newSendWatch(w, budget)
	defer watch.stop()
	reply := func(r stakeReply, code int) int {
		if _, encoded := watch.answer(r); !encoded {
			return exitFailed
		}
		return code
	}
	if !d.OK {
		return reply(stakeReply{Why: d.Why}, d.Code)
	}
	if !yes {
		return reply(stakeReply{OK: true, Plan: d.Plan, Warning: d.Warning}, exitStopped)
	}
	if op == "add" {
		a, err := identity.BeginStakeAdd(c, keydir, addr, amount)
		if err != nil {
			return reply(stakeReply{Plan: d.Plan, Why: "the add-stake could not be prepared: " + err.Error()}, exitRefused)
		}
		watch.broadcast.Store(true)
		result := a.Send(c, keydir, "add-stake")
		notSent := errors.Is(result.Err, chaincli.ErrMessageRefused)
		if notSent || result.Height > 0 {
			_ = identity.EndStakeAdd(keydir, result.Height)
		}
		if result.Executed {
			return reply(stakeReply{OK: true, Sent: true, Plan: d.Plan, Result: fmt.Sprintf("Recorded at height %d.", result.Height)}, exitStopped)
		}
		why := identity.FirstLine(result.Output)
		if result.Err != nil {
			why = result.Err.Error()
		}
		if notSent {
			return reply(stakeReply{Plan: d.Plan, Why: "the add-stake was not sent (" + why + ")"}, exitFailed)
		}
		if result.Height > 0 {
			return reply(stakeReply{Plan: d.Plan, Why: fmt.Sprintf("the add-stake failed at height %d", result.Height)}, exitFailed)
		}
		// Keep the verb's unknown outcome when the node refused admission without a result in a block.
		return reply(stakeReply{Plan: d.Plan, Unknown: true, Why: "the add-stake has an unknown outcome (" + why + "): run " + hostcmd.Miner("stake clear-pause") + " and read the stake again before retrying"}, exitFailed)
	}
	notSent := func() { _ = identity.EndStakeWithdrawal(keydir) } // a withdrawal proven not sent lifts its marker
	policyNote := ""
	if op == "withdraw" {
		if _, err := identity.ReadStakeWithdrawals(keydir); err != nil {
			return reply(stakeReply{Plan: d.Plan, Why: "the withdrawal journal could not be read"}, exitRefused)
		}
		marker := identity.WithdrawalMarker{Amount: amount, At: in.BlockTime}
		if in.Record.Stake >= 0 {
			marker.Before, marker.BeforeRead = uint64(in.Record.Stake), true
		}
		if err := identity.BeginStakeWithdrawal(keydir, marker); err != nil {
			why := "the automatic staking pause could not be saved: " + err.Error()
			if _, exists, _ := identity.ReadWithdrawalMarker(keydir); exists {
				why = "an earlier withdrawal is not confirmed and the chain did not settle it: run " + hostcmd.Miner("stake clear-pause") + " to read what the chain holds and lift the pause, then send this withdrawal again"
			}
			return reply(stakeReply{Plan: d.Plan, Why: why}, exitRefused)
		}
		// The settings are lowered before the broadcast: lowering can never stake the withdrawn funds again, so it is
		// safe whatever becomes of the transaction. Put back only when the transaction is proven not sent.
		next, says := identity.PolicyAfterWithdrawal(in.Policy, uint64(in.Record.Stake)-amount, in.Role.RoleMin, in.RoleRead)
		if says != "" {
			raw, existed, err := identity.SnapshotAutoStakePolicy(keydir)
			if err == nil {
				err = identity.WriteAutoStakePolicy(keydir, next)
			}
			if err != nil {
				_ = identity.EndStakeWithdrawal(keydir)
				return reply(stakeReply{Plan: d.Plan, Why: "the automatic staking settings could not be lowered, so nothing was sent: " + err.Error()}, exitRefused)
			}
			notSent = func() {
				_ = identity.EndStakeWithdrawal(keydir)
				_ = identity.RestoreAutoStakePolicy(keydir, raw, existed)
			}
			policyNote = " " + says
		}
	}
	watch.broadcast.Store(true)
	out, err := c.TxRetry("unbond-stake", []string{c.ID, strconv.FormatUint(amount, 10)}, nil, func(out string) bool {
		return strings.Contains(out, "account sequence mismatch")
	})
	doc, code, parsed := chaincli.Transaction(out)
	cached := parsed && chaincli.InMempoolCache(doc, code)
	if op == "withdraw" && parsed && (code == 0 || cached) {
		// The hash of the broadcast goes into the marker, so that a later pass can read the chain and settle it.
		_ = identity.RecordStakeWithdrawalTx(keydir, wire.Text(doc["txhash"]))
	}
	if err != nil {
		if errors.Is(err, chaincli.ErrMessageRefused) {
			if op == "withdraw" {
				notSent()
			}
			return reply(stakeReply{Plan: d.Plan, Why: "the transaction was not sent (" + err.Error() + ")"}, exitFailed)
		}
		return reply(stakeReply{Plan: d.Plan, Unknown: true, Why: "the transaction may have been sent (" + err.Error() + "): " + identity.FirstLine(out) + ": read the stake again before you send it again"}, exitFailed)
	}
	height, ok := c.Fate(out)
	if !ok {
		if op == "withdraw" && parsed && code != 0 && !cached {
			notSent()
		}
		return reply(stakeReply{Plan: d.Plan, Unknown: true, Why: "the transaction is not recorded as executed (" + identity.FirstLine(out) + "): read the stake again before you send it again"}, exitFailed)
	}
	result := fmt.Sprintf("Recorded at height %d.", height)
	if op == "withdraw" {
		now, _ := identity.BlockTime(c)
		entry := stakeWithdrawal{Amount: amount, Height: height, At: now}
		if doc, code, ok := chaincli.Transaction(out); ok && code == 0 {
			entry.Tx = wire.Text(doc["txhash"])
			if r, err := c.Read("query", "tx", entry.Tx, "--output", "json"); err == nil {
				entry.Completes = completionTime(r)
			}
		}
		journal = append(journal, entry)
		if err := writeStakeJournal(keydir, journal); err != nil {
			result += " The withdrawal list of this machine could not be written: " + err.Error()
		} else if err := identity.EndStakeWithdrawal(keydir); err != nil {
			result += " Automatic staking remains paused because the withdrawal marker could not be cleared."
		}
		if entry.Completes > 0 {
			result += " The chain pays it after " + utcDate(entry.Completes) + "."
		}
		result += policyNote
	}
	return reply(stakeReply{OK: true, Sent: true, Plan: d.Plan, Result: result}, exitStopped)
}

// completionTime is the completion_time of the stake_unbonding event of a transaction result
// (x/jobs/keeper/msg_server_stake.go::UnbondStake), or 0 when the result carries none.
func completionTime(tx wire.Object) int64 { return identity.CompletionTime(tx) }

func utcDate(unix int64) string { return time.Unix(unix, 0).UTC().Format("2006-01-02 15:04 UTC") }

func readStakeJournal(keydir string) []stakeWithdrawal {
	list, _ := identity.ReadStakeWithdrawals(keydir)
	return list
}

func writeStakeJournal(keydir string, list []stakeWithdrawal) error {
	return identity.WriteStakeWithdrawals(keydir, list)
}
