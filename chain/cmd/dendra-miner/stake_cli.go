package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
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

// stakeJournal is where the withdrawals this verb sent are kept, in the keys directory, so that the page can show when
// each is paid: the chain has no query that lists the unbonding queue of a miner.
const (
	stakeJournal    = "stake-withdrawals.json"
	stakeJournalMax = 32
)

// stakeWithdrawal is one withdrawal this machine sent and the chain recorded.
type stakeWithdrawal struct {
	Amount    uint64 `json:"amount_udndr"`
	Tx        string `json:"tx"`
	Height    uint64 `json:"height"`
	At        int64  `json:"requested_at"`
	Completes int64  `json:"completes_at"` // 0: the chain's event was not read
}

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
		return refuse(exitRefused, "only the creator of the miner moves its stake, and it is "+in.Record.Creator+", not this machine's key "+in.Address+": the owner wallet signs it")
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
	return d
}

// stakeDoc is what `stake read` prints. A number the verb did not read is absent from the document and named in
// Unread: the page shows "?", never a zero.
type stakeDoc struct {
	Schema        int               `json:"schema"`
	MinerID       string            `json:"miner_id"`
	Registered    *bool             `json:"registered,omitempty"`
	Creator       string            `json:"creator,omitempty"`
	Address       string            `json:"machine_address"`
	CanSign       bool              `json:"can_sign"`
	Stake         *uint64           `json:"stake_udndr,omitempty"`
	Required      *uint64           `json:"required_udndr,omitempty"`
	RoleMin       *uint64           `json:"role_min_udndr,omitempty"`
	RequiredAt    int64             `json:"required_at,omitempty"`
	RequiredFrom  string            `json:"required_source,omitempty"`
	Balance       *uint64           `json:"balance_udndr,omitempty"`
	FeeReserve    uint64            `json:"fee_reserve_udndr"`
	AddCap        uint64            `json:"add_cap_udndr"`
	WithdrawCap   uint64            `json:"withdraw_cap_udndr"`
	UnbondingSecs uint64            `json:"unbonding_seconds,omitempty"`
	MaxEntries    uint64            `json:"max_unbonding_entries,omitempty"`
	Withdrawals   []stakeWithdrawal `json:"withdrawals"`
	Unread        []string          `json:"unread"`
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
		fmt.Fprintln(os.Stderr, "usage: dendra-miner stake read | add <udndr> [--yes] | withdraw <udndr> [--yes]  [--keydir D]")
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
	if op == "add" || op == "withdraw" {
		if len(rest) == 0 {
			return usage()
		}
		amountText, rest = rest[0], rest[1:]
	}
	if (op != "read" && op != "add" && op != "withdraw") || flags.Parse(rest) != nil || flags.NArg() != 0 || (op == "read" && *yes) {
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
	amount, ok := parseStakeAmount(amountText)
	if !ok {
		return stakeRefused(os.Stdout, exitRefused, "the amount is not a whole number of udndr")
	}
	return stakeSend(c, addr, s, *keydir, op, amount, *yes, os.Stdout)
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
func stakeReadings(c *chaincli.Chain, addr string, s *config.Settings, keydir string) (stakeInput, []stakeWithdrawal) {
	in := stakeInput{ID: c.ID, Address: addr}
	in.Record = identity.Registry(c, c.ID)
	in.Role, in.RoleRead = identity.ReadRoleStake(c, registrationRole(s), 0)
	in.Balance, in.BalanceRead = identity.Balance(c, addr)
	if out, _, err := chaincli.Command("", append(append([]string{"query", "jobs", "params", "--output", "json"}, c.NodeFlags()...), "--")...); err == nil {
		in.Unbonding = parseUnbonding([]byte(out))
	}
	journal := readStakeJournal(keydir)
	now, _ := identity.BlockTime(c)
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
	in, journal := stakeReadings(c, addr, s, keydir)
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
	if doc.CanSign {
		doc.AddCap, doc.WithdrawCap = stakeCaps(in)
	}
	if json.NewEncoder(w).Encode(doc) != nil {
		return exitFailed
	}
	return exitStopped
}

// stakeSend is one add or withdraw of the identity c.ID, whose key is addr: the readings, the plan, and with yes the
// transaction, then the proof that the chain recorded it.
func stakeSend(c *chaincli.Chain, addr string, s *config.Settings, keydir, op string, amount uint64, yes bool, w io.Writer) int {
	in, journal := stakeReadings(c, addr, s, keydir)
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
	sub := map[string]string{"add": "add-stake", "withdraw": "unbond-stake"}[op]
	watch.broadcast.Store(true)
	out, err := c.Tx(sub, []string{c.ID, strconv.FormatUint(amount, 10)}, nil)
	if err != nil {
		if errors.Is(err, chaincli.ErrMessageRefused) {
			return reply(stakeReply{Plan: d.Plan, Why: "the transaction was not sent (" + err.Error() + ")"}, exitFailed)
		}
		return reply(stakeReply{Plan: d.Plan, Unknown: true, Why: "the transaction may have been sent (" + err.Error() + "): " + identity.FirstLine(out) + ": read the stake again before you send it again"}, exitFailed)
	}
	height, ok := c.Fate(out)
	if !ok {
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
		if len(journal) > stakeJournalMax {
			journal = journal[len(journal)-stakeJournalMax:]
		}
		if err := writeStakeJournal(keydir, journal); err != nil {
			result += " The withdrawal list of this machine could not be written: " + err.Error()
		}
		if entry.Completes > 0 {
			result += " The chain pays it after " + utcDate(entry.Completes) + "."
		}
	}
	return reply(stakeReply{OK: true, Sent: true, Plan: d.Plan, Result: result}, exitStopped)
}

// completionTime is the completion_time of the stake_unbonding event of a transaction result
// (x/jobs/keeper/msg_server_stake.go::UnbondStake), or 0 when the result carries none.
func completionTime(tx wire.Object) int64 {
	list, _ := tx["events"].([]any)
	for _, e := range list {
		ev := wire.Obj(e)
		if wire.Text(ev["type"]) != "stake_unbonding" {
			continue
		}
		attrs, _ := ev["attributes"].([]any)
		for _, a := range attrs {
			at := wire.Obj(a)
			if wire.Text(at["key"]) == "completion_time" {
				if n, err := strconv.ParseInt(wire.Text(at["value"]), 10, 64); err == nil && n > 0 {
					return n
				}
			}
		}
	}
	return 0
}

func utcDate(unix int64) string { return time.Unix(unix, 0).UTC().Format("2006-01-02 15:04 UTC") }

func readStakeJournal(keydir string) []stakeWithdrawal {
	raw, err := os.ReadFile(filepath.Join(keydir, stakeJournal))
	if err != nil {
		return nil
	}
	var list []stakeWithdrawal
	if json.Unmarshal(raw, &list) != nil || len(list) > stakeJournalMax {
		return nil
	}
	return list
}

func writeStakeJournal(keydir string, list []stakeWithdrawal) error {
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(keydir, ".stake-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(raw); err == nil {
		err = f.Chmod(0o600)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(keydir, stakeJournal))
}
