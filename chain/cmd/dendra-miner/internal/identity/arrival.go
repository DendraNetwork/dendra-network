package identity

import (
	"encoding/json"
	"errors"
	"math"
	"os/exec"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The arrival of a newcomer on the mainnet (R273, R275, audit of the genesis B1 and B3): a fresh key with no coin and no
// account. The chain refuses every transaction of a signer it has no account for, so the kit asks the account service
// to open the machine key's account first (internal/account); then it registers at the stake the chain requires of its
// role at the time the transaction lands, 0 during the first 30 days of the welcome, read from the chain's own rule
// (x/jobs/keeper/query_required_stake.go::RequiredStake), never computed a second way when the chain answers.

// The roles a required stake is asked for (dendrad query jobs required-stake [miner|judge|both]).
const (
	RoleMiner = "miner"
	RoleJudge = "judge"
	RoleBoth  = "both"
)

// RoleStake is the chain's answer for one role at one block time: the stake the role must hold then, the role's
// minimum (where the ramp of the welcome ends), the time read, and where the answer came from ("query", or "params"
// when the chain's binary has no required-stake query and the kit applied the miner's rule to the params).
type RoleStake struct {
	Required, RoleMin uint64
	At                int64
	Source            string
}

// ReadRoleStake reads the stake role must hold margin seconds after the node's latest block: the time a transaction
// sent now lands by, at the latest. The required stake only rises with time, so a stake read for that time is at
// least what the chain asks when the transaction arrives. ok false when the block time, the query and the params are
// not read; a judge alone has no fallback, its minimum is not in the params a chain without the query has.
func ReadRoleStake(c *chaincli.Chain, role string, margin int64) (RoleStake, bool) {
	now, ok := BlockTime(c)
	if !ok {
		return RoleStake{}, false
	}
	return ReadRoleStakeAt(c, role, now+margin)
}

// ReadRoleStakeAt reads the stake role must hold at the block time at: the query's answer for that time, or the
// miner's rule applied to the params when the chain's binary has no query.
func ReadRoleStakeAt(c *chaincli.Chain, role string, at int64) (RoleStake, bool) {
	args := []string{"query", "jobs", "required-stake", "--at-time", strconv.FormatInt(at, 10), "--output", "json"}
	args = append(append(args, c.NodeFlags()...), "--", role)
	out, _, err := chaincli.Command("", args...)
	if err == nil {
		if rs, ok := ParseRoleStake([]byte(out), at); ok {
			return rs, true
		}
	}
	if role == RoleJudge {
		return RoleStake{}, false
	}
	out, _, err = chaincli.Command("", append(append([]string{"query", "jobs", "params", "--output", "json"}, c.NodeFlags()...), "--")...)
	if err != nil {
		return RoleStake{}, false
	}
	sp, ok := ParseStakeParams([]byte(out))
	if !ok {
		return RoleStake{}, false
	}
	return RoleStake{Required: RequiredStake(sp.MinStake, sp.Open, at), RoleMin: sp.MinStake, At: at, Source: "params"}, true
}

// RampAhead is the start of the welcome's ramp read in the params, when it is still ahead of now: until then the
// chain requires the entry stake, and from the second after it a stake that rises each second. A ramp that starts
// at the end of the phase is the mainnet's cliff (ramp_start_time = ramp_end_time = end_time): the role's minimum from
// that second, prepared the same way. ok false when the params are not read, the open phase is off, the ramp has
// started, or its start is past the end of the phase.
func RampAhead(c *chaincli.Chain, now int64) (int64, bool) {
	out, _, err := chaincli.Command("", append(append([]string{"query", "jobs", "params", "--output", "json"}, c.NodeFlags()...), "--")...)
	if err != nil {
		return 0, false
	}
	sp, ok := ParseStakeParams([]byte(out))
	if !ok || !sp.Open.Enabled || now >= sp.Open.RampStart || sp.Open.RampStart > sp.Open.EndAt {
		return 0, false
	}
	return sp.Open.RampStart, true
}

// ParseRoleStake reads `dendrad query jobs required-stake ... --output json`. The chain writes the proto3 JSON, which
// omits a zero: an absent stake is 0, the stake of the welcome's first days. The answer is read only when it names the
// time asked: an empty document, or another command's answer, is not a required stake of 0.
func ParseRoleStake(out []byte, at int64) (RoleStake, bool) {
	d, err := wire.Parse(out)
	if err != nil {
		return RoleStake{}, false
	}
	got, ok := zeroInt(d, "at_time")
	if !ok || got != at {
		return RoleStake{}, false
	}
	req, ok1 := wire.ZeroUint(d, "required_stake_udndr")
	min, ok2 := wire.ZeroUint(d, "role_min_stake_udndr")
	if !ok1 || !ok2 {
		return RoleStake{}, false
	}
	if v, present := d["open_phase_active"]; present {
		if _, isBool := v.(bool); !isBool {
			return RoleStake{}, false
		}
	}
	return RoleStake{Required: req, RoleMin: min, At: at, Source: "query"}, true
}

// ArrivalStake is the stake a registration carries: the stake the chain requires, 0 included, when it is within the
// cap. The rule 0 < amt <= `CAP` is for an amount sent out of a balance; a required stake of 0 sends nothing and is what
// the welcome asks (R273 e). "" is the reason when the stake can be sent.
func ArrivalStake(required, cap uint64) (int64, string) {
	if required > cap || required > math.MaxInt64 {
		return 0, "stake_above_cap"
	}
	return int64(required), ""
}

// The states of an account (AccountOf).
const (
	AccountPresent = "present"
	AccountAbsent  = "absent"
	AccountUnread  = "unread"
)

// AccountOf reads whether the chain has an account for addr (`dendrad query auth account`): present, absent when the
// chain answers NotFound, unread for anything else.
func AccountOf(c *chaincli.Chain, addr string) string {
	args := append([]string{"query", "auth", "account", "--output", "json"}, c.NodeFlags()...)
	out, stderr, err := chaincli.Command("", append(append(args, "--"), addr)...)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && notFound.MatchString(strings.TrimSpace(stderr)) {
			return AccountAbsent
		}
		return AccountUnread
	}
	d, perr := wire.Parse([]byte(out))
	if perr != nil {
		return AccountUnread
	}
	acc := wire.Obj(d["account"])
	if acc == nil {
		return AccountUnread
	}
	if strings.EqualFold(wire.Text(acc["address"]), addr) {
		return AccountPresent
	}
	// A module account, or the Any of another account type, carries the address one level down.
	if base := wire.Obj(acc["base_account"]); base != nil && strings.EqualFold(wire.Text(base["address"]), addr) {
		return AccountPresent
	}
	if v, ok := acc["value"]; ok {
		if raw, err := json.Marshal(v); err == nil && strings.Contains(strings.ToLower(string(raw)), strings.ToLower(addr)) {
			return AccountPresent
		}
	}
	return AccountUnread
}

// dndr is an amount in the daemon's log: DNDR, and the udndr in parentheses (R277: a technical line).
func dndr[T int64 | uint64](n T) string {
	if n < 0 {
		return "-" + units.Technical(uint64(-int64(n)))
	}
	return units.Technical(uint64(n))
}
