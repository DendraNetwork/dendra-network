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

// New miners need an on-chain account before registration, even during the zero-stake welcome period.

// The roles a required stake is asked for (dendrad query jobs required-stake [miner|judge|both]).
const (
	RoleMiner = "miner"
	RoleJudge = "judge"
	RoleBoth  = "both"
)

// RoleStake records a role's requirements at one block time.
type RoleStake struct {
	Required, RoleMin uint64
	At                int64
	Source            string
}

// ReadRoleStake allows for a rising minimum while the registration is in flight.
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

// RampAhead includes a minimum that starts all at once when the welcome period ends.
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

// ParseRoleStake checks the required stake reply before registration.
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

// ArrivalStake allows for the stake requirement to rise before inclusion.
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

// Include the exact chain units in the daemon log.
func dndr[T int64 | uint64](n T) string {
	if n < 0 {
		return "-" + units.Technical(uint64(-int64(n)))
	}
	return units.Technical(uint64(n))
}
