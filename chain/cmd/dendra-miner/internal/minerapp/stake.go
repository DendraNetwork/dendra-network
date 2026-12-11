//go:build linux

package minerapp

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

// The Stake page. The figures come from `dendra-miner stake read` run in the miner's container, and the two buttons
// run `dendra-miner stake add|withdraw` there (cmd/dendra-miner/stake_cli.go): the container holds the key and signs, this
// package never does. The verb holds every amount to 0 < amount <= cap and prints a plan first; the page shows
// the plan and sends only what the operator confirms. A miner created by an owner wallet is read and never signed.

var amountRE = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)

type stakeControls struct {
	CanSign               bool
	AddCap, WithdrawCap   string // udndr, digits; "" when the page offers no such action
	AddText, WithdrawText string // the same amounts in DNDR
	Reason                string
}

// stakeVerbs are the actions of the page: the plan of a message, then the message.
var stakeVerbs = map[string][2]string{
	"stake-add-plan":      {"add", ""},
	"stake-add":           {"add", "--yes"},
	"stake-withdraw-plan": {"withdraw", ""},
	"stake-withdraw":      {"withdraw", "--yes"},
}

func isStakeVerb(verb string) bool { _, ok := stakeVerbs[verb]; return ok }

// isStakeSend is a stake verb that signs, as opposed to its plan.
func isStakeSend(verb string) bool { return stakeVerbs[verb][1] != "" }

// stakeDockerLimit is how long the app waits for the container to answer a stake send, and stakeActionLimit the
// deadline of the whole action. Both outlast the verb's own budget (chaincli.StakeSendBudget), which answers first;
// they are variables so a bench can shorten them.
var (
	stakeDockerLimit = chaincli.StakeSendBudget + 15*time.Second
	stakeActionLimit = stakeDockerLimit + 10*time.Second
)

// outcomeUnknown is the error of a send that may have reached the chain: the transaction was broadcast, or the miner
// did not say it was not. The slot takes no other send until the stake has been read again.
type outcomeUnknown struct{ why string }

func (e outcomeUnknown) Error() string { return e.why }

const unknownTail = " Read the stake again (open the Stake page) before you send another change."

// errStakeUnresolved is written as a Go error string; install.go::sentence gives the page its capital and its period.
var errStakeUnresolved = errors.New("the last stake change from this page has no answer yet: it may have been sent. Open the Stake page to read the stake again before you send another change")

type longRun struct{}

// text keeps a line of the verb's answer printable: the answer comes from the container, and the page shows it.
func text(s string, limit int) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		} else {
			b.WriteByte(' ')
		}
		if b.Len() >= limit {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// stakeAct runs one action of the page and returns the text the page shows. amount is udndr, digits.
func (i *installation) stakeAct(ctx context.Context, t target, verb, amount string) (string, error) {
	spec, ok := stakeVerbs[verb]
	if !ok || !amountRE.MatchString(amount) {
		return "", errors.New("the amount is not a whole number above zero")
	}
	if _, err := strconv.ParseUint(amount, 10, 64); err != nil {
		return "", errors.New("the amount is out of range")
	}
	args := []string{"exec", t.CID, minerBin, "stake", spec[0], amount}
	if spec[1] != "" {
		args = append(args, spec[1])
		ctx = context.WithValue(ctx, longRun{}, true)
	}
	send := spec[1] != ""
	raw, err := i.run(ctx, args...)
	d := decode(raw)
	if value(d, "schema") != "1" {
		switch {
		case send:
			return "", outcomeUnknown{"The stake change may have been sent: the miner gave no usable answer in time." + unknownTail}
		case err != nil:
			return "", errors.New("the miner could not run the stake check")
		}
		return "", errors.New("the miner's stake answer was not understood")
	}
	if item(d, "ok") != true {
		why := text(value(d, "why"), 400)
		if why == "" {
			why = "the miner refused the request"
		}
		if item(d, "unknown") == true {
			return "", outcomeUnknown{why + unknownTail}
		}
		return "", errors.New(why)
	}
	plan := text(value(d, "plan"), 600)
	if warn := text(value(d, "warning"), 300); warn != "" {
		plan += "\n" + warn
	}
	if spec[1] == "" {
		return plan, nil
	}
	if item(d, "sent") != true {
		return "", outcomeUnknown{"The miner did not confirm that the transaction was sent, so it may have been." + unknownTail}
	}
	return plan + "\n" + text(value(d, "result"), 300), nil
}

// stakeView is the Stake page: the groups of figures, and the controls.
func (i *installation) stakeView(ctx context.Context, t target) ([]group, *stakeControls) {
	ctl := &stakeControls{}
	g := group{Title: "Stake"}
	w := group{Title: "Withdrawals sent from this machine"}
	d := i.doc(ctx, t.CID, minerBin, "stake", "read")
	if value(d, "schema") != "1" {
		d = nil
	} else if t.Slot >= 0 && t.Slot < len(i.actions) {
		// The stake has been read again: a send that had no answer is no longer held back.
		a := &i.actions[t.Slot]
		a.mu.Lock()
		if !a.sending {
			a.unresolved = false
		}
		a.mu.Unlock()
	}
	g.add("Miner ID", word(value(d, "miner_id")))
	reg := ""
	switch item(d, "registered") {
	case true:
		reg = "Registered"
	case false:
		reg = "Not registered yet"
	}
	g.add("Registration", reg)
	stake, required := value(d, "stake_udndr"), value(d, "required_udndr")
	g.add("Stake held", amount(stake))
	g.add("Stake the chain requires now", amount(required))
	if s, e1 := strconv.ParseUint(stake, 10, 64); e1 == nil {
		if r, e2 := strconv.ParseUint(required, 10, 64); e2 == nil {
			if s >= r {
				g.add("Above the requirement by", amount(strconv.FormatUint(s-r, 10)))
			} else {
				g.add("Short of the requirement by", amount(strconv.FormatUint(r-s, 10)))
			}
		}
	}
	g.add("Minimum of the role", amount(value(d, "role_min_udndr")))
	g.add("Balance of this machine's key", amount(value(d, "balance_udndr")))
	if secs, err := strconv.ParseUint(value(d, "unbonding_seconds"), 10, 64); err == nil && secs > 0 {
		g.add("Withdrawal delay", delay(secs))
	} else {
		g.add("Withdrawal delay", "")
	}
	signer := ""
	creator := account(value(d, "creator"))
	switch {
	case item(d, "can_sign") == true:
		signer = "This machine's key created the miner: it can add and withdraw stake here"
	case creator != "":
		signer = "The owner wallet " + creator + " created the miner: it signs stake changes, not this page"
		ctl.Reason = signer
	}
	g.add("Who signs", signer)
	if item(d, "can_sign") == true {
		ctl.CanSign = true
		if c := value(d, "add_cap_udndr"); amountRE.MatchString(c) {
			ctl.AddCap, ctl.AddText = c, amount(c)
		}
		if c := value(d, "withdraw_cap_udndr"); amountRE.MatchString(c) {
			ctl.WithdrawCap, ctl.WithdrawText = c, amount(c)
		}
	} else if ctl.Reason == "" {
		ctl.Reason = "The miner's stake could not be read, so no stake change is offered."
	}
	if list, ok := d["withdrawals"].([]any); ok {
		for _, e := range list {
			m, _ := e.(map[string]any)
			at, _ := strconv.ParseInt(value(m, "requested_at"), 10, 64)
			due, _ := strconv.ParseInt(value(m, "completes_at"), 10, 64)
			when := "time not recorded"
			if at > 0 {
				when = time.Unix(at, 0).UTC().Format("2006-01-02 15:04 UTC")
			}
			state := "release time not read from the chain"
			if due > 0 {
				state = "paid after " + time.Unix(due, 0).UTC().Format("2006-01-02 15:04 UTC")
				if time.Now().Unix() > due {
					state += " (due: the chain pays it unless an open obligation holds it)"
				}
			}
			w.add("Requested "+when, amount(value(m, "amount_udndr"))+" · "+state)
		}
	}
	if len(w.Fields) == 0 {
		w.add("Pending", "None sent from this machine")
	}
	w.add("Where the chain stands", "The chain lists no miner's withdrawal queue, so this list is what this machine sent; a withdrawal sent from another wallet or app is not shown.")
	return []group{g, w}, ctl
}

// delay writes a count of seconds as days when it is whole days, else as hours.
func delay(secs uint64) string {
	if secs%86400 == 0 {
		return plural(secs/86400, "day")
	}
	if secs%3600 == 0 {
		return plural(secs/3600, "hour")
	}
	return plural(secs, "second")
}

func plural(n uint64, unit string) string {
	s := strconv.FormatUint(n, 10) + " " + unit
	if n != 1 {
		s += "s"
	}
	return s
}
