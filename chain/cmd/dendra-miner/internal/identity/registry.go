package identity

import (
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/jobwalk"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The three states of a registry reading.
const (
	RegistryPresent = "present"
	RegistryAbsent  = "absent"
	RegistryUnread  = "unread"
)

type Registration struct {
	State                                           string
	Creator, Operator, Region, EncPubkey, VRFPubkey string
	// An empty PayoutAddress sends income to the operator.
	PayoutAddress string
	Stake         int64
	Why           string
}

// Payee is the account the chain pays this record's income to (x/jobs/keeper/payee.go::PayeeOf): the payout
// address when one is recorded, else the operator.
func (r Registration) Payee() string {
	if r.PayoutAddress != "" {
		return r.PayoutAddress
	}
	return r.Operator
}

var notFound = regexp.MustCompile(`^(?:Error: )?rpc error: code = NotFound\b`)

// Registry treats only NotFound as absence. A failed query leaves registration unknown.
func Registry(c *chaincli.Chain, mid string) Registration {
	return RegistryAt(c, mid, 0)
}

// RegistryAt reads the registration at a specified block. Height zero selects the latest block.
func RegistryAt(c *chaincli.Chain, mid string, height uint64) Registration {
	args := []string{"query", "jobs", "get-miner", "--output", "json"}
	if height > 0 {
		args = append(args, "--height", strconv.FormatUint(height, 10))
	}
	args = append(args, c.NodeFlags()...)
	args = append(append(args, "--"), mid)
	out, stderr, err := chaincli.Command("", args...)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && notFound.MatchString(strings.TrimSpace(stderr)) {
			return Registration{State: RegistryAbsent}
		}
		why := strings.Join(strings.Fields(stderr+" "+err.Error()), " ")
		if len(why) > 200 {
			why = why[:200]
		}
		return Registration{State: RegistryUnread, Why: why}
	}
	d, perr := wire.Parse([]byte(out))
	if perr != nil {
		if notFound.MatchString(out) {
			return Registration{State: RegistryAbsent}
		}
		why := strings.Join(strings.Fields(out), " ")
		if len(why) > 200 {
			why = why[:200]
		}
		if why == "" {
			why = "no answer"
		}
		return Registration{State: RegistryUnread, Why: why}
	}
	return RegistrationOf(wire.Obj(d["miner"]), mid)
}

// RegistrationOf validates the miner record before using its keys or stake.
func RegistrationOf(m wire.Object, mid string) Registration {
	if mid == "" || m["miner_id"] != mid {
		return Registration{State: RegistryUnread, Why: "the answer is not a miner record"}
	}
	var r Registration
	for _, f := range []struct {
		key string
		dst *string
	}{
		{"creator", &r.Creator}, {"operator", &r.Operator}, {"region", &r.Region},
		{"enc_pubkey", &r.EncPubkey}, {"vrf_pubkey", &r.VRFPubkey}, {"payout_address", &r.PayoutAddress},
	} {
		if v, present := m[f.key]; present {
			s, ok := v.(string)
			if !ok {
				return Registration{State: RegistryUnread, Why: f.key + " is not a string"}
			}
			*f.dst = s
		}
	}
	if r.Creator == "" || r.Operator == "" {
		return Registration{State: RegistryUnread, Why: "missing miner account"}
	}
	for _, addr := range []string{r.Creator, r.Operator, r.PayoutAddress} {
		if strings.ContainsFunc(addr, unicode.IsSpace) || strings.ContainsRune(addr, unicode.ReplacementChar) {
			return Registration{State: RegistryUnread, Why: "invalid miner account"}
		}
	}
	stake, ok := wire.ZeroUint63(m, "stake")
	if !ok {
		return Registration{State: RegistryUnread, Why: "invalid stake"}
	}
	r.State, r.Stake = RegistryPresent, stake
	return r
}

// IdentityMismatchText is the notice of a chain that records another key as the operator of mid.
func IdentityMismatchText(mid, operator, addr, slot, creator string) string {
	s := strings.TrimSpace(slot)
	var where string
	switch {
	case s == "0":
		where = "this installation's primary miner keys volume"
	case s != "" && strings.Trim(s, "0123456789") == "" && !strings.HasPrefix(s, "0"):
		where = fmt.Sprintf("the miner keys volume of card slot %s", s)
	default:
		where = "the miner keys volume for the identity shown in the miner app"
	}
	mine := ""
	if creator != "" && strings.EqualFold(creator, addr) {
		mine = "\n             That creator is this machine's key: this machine can sign it."
	}
	region := Shell([]string{NoRegion})
	return fmt.Sprintf("[daemon] IDENTITY MISMATCH: '%s' is registered on-chain for another operator. This machine cannot submit work. Check for a swapped volume with "+hostcmd.Docker("volume ls")+" and restore the original keys in %s. Verify with "+hostcmd.Miner("selftest --only C3")+".\n"+
		"If the change was intentional, only the registered creator can assign this machine. Review "+hostcmd.Dendrad("tx jobs update-miner --help")+" first.%s Replace <that key> with the creator's key name.\n"+
		"    dendrad tx jobs update-miner %s %s %s 0 --from <that key>", mid, where, mine, mid, addr, region)
}

// CheckOperator verifies that this machine controls the registered operator key.
func CheckOperator(r Registration, mid, addr, slot, said string, log io.Writer) (state string, mismatch map[string]string, read bool) {
	if r.State != RegistryPresent || r.Operator == "" {
		return said, nil, false
	}
	if !strings.EqualFold(r.Operator, addr) {
		if said != "mismatch" {
			logf(log, "%s", IdentityMismatchText(mid, r.Operator, addr, slot, r.Creator))
		}
		return "mismatch", map[string]string{"operator": r.Operator, "address": addr}, true
	}
	if said == "mismatch" {
		logf(log, "[daemon] %s: the chain records this machine's key (%s) as its operator again; its commits are accepted.", mid, addr)
	}
	return "ok", nil, true
}

// Compare the local encryption key with its anchor, allowing for a missing anchor.
const (
	EncOK         = "ok"
	EncMismatch   = "mismatch"
	EncUnanchored = "unanchored"
)

// EncKey is the encryption key reading the state document keeps (enc_key).
type EncKey struct {
	State, Anchored, Local string
}

// CheckEncKey compares the local encryption key with the one anchored on chain.
func CheckEncKey(r Registration, mid, local, said, keyringFlags string, log io.Writer) (string, *EncKey) {
	if r.State != RegistryPresent {
		return said, nil
	}
	anchored := strings.ToLower(strings.TrimSpace(r.EncPubkey))
	local = strings.ToLower(strings.TrimSpace(local))
	state := EncMismatch
	if anchored == "" {
		state = EncUnanchored
	} else if anchored == local {
		state = EncOK
	}
	if state != said {
		rotate := "Review " + hostcmd.Dendrad("tx jobs rotate-miner-keys --help") + " with the owner before changing any key. Run " + hostcmd.Miner("selftest --only C3") + " to check registration."
		switch {
		case state == EncMismatch:
			logf(log, "[daemon] encryption key mismatch for %s. This machine cannot open jobs or prove availability. A different volume may be mounted. Check "+hostcmd.Docker("volume ls")+" and restore the original backup. %s", mid, rotate)
		case state == EncUnanchored:
			logf(log, "[daemon] no encryption key anchored on chain for %s. Clients need a registered key to send work. Registration may be incomplete. %s", mid, rotate)
		case said == EncMismatch:
			logf(log, "[daemon] %s: the chain anchors this node's encryption key again; availability proofs resume.", mid)
		}
	}
	return state, &EncKey{State: state, Anchored: anchored, Local: local}
}

// VRFKeyNotice reports the result of the key check at startup.
func VRFKeyNotice(mid, vpk string, onchain *string) string {
	if onchain == nil {
		return ""
	}
	if *onchain == "" {
		if vpk != "" {
			return fmt.Sprintf("[daemon] NO VRF KEY anchored on chain for %s. This machine has one, but registration may be incomplete. Review "+hostcmd.Dendrad("tx jobs rotate-miner-keys --help")+" with the owner and check "+hostcmd.Miner("selftest --only C3")+".", mid)
		}
		return "[daemon] NO VRF KEY, on-chain or locally. The image may be incomplete. Restore the verified release and run " + hostcmd.Miner("selftest --only C3") + " to check the registration."
	}
	if vpk != "" && strings.ToLower(strings.TrimSpace(*onchain)) != strings.ToLower(strings.TrimSpace(vpk)) {
		return fmt.Sprintf("[daemon] VRF key mismatch for %s. The registered key differs from the local one, so proofs fail. Check "+hostcmd.Docker("volume ls")+" for a switched volume. Restore the matching backup and run "+hostcmd.Miner("selftest --only C3")+".", mid)
	}
	return ""
}

// AnchoredVRF is the vrf_pubkey anchored for a record read, or nil when no record was read.
func AnchoredVRF(r Registration) *string {
	if r.State != RegistryPresent {
		return nil
	}
	v := r.VRFPubkey
	return &v
}

// Balance is the udndr held by addr: the amount read, 0 when the answer was read and names no udndr
// (proto3 omits an empty balance), and ok false when nothing was read.
func Balance(c *chaincli.Chain, addr string) (int64, bool) {
	query := func(args ...string) (wire.Object, error) {
		args = append(args, "--output", "json")
		out, _, err := chaincli.Command("", append(args, c.NodeFlags()...)...)
		if err != nil {
			return nil, err
		}
		return wire.Parse([]byte(out))
	}
	d, err := query("query", "bank", "balances", addr)
	if err != nil {
		return 0, false
	}
	key, err := jobwalk.NextKey(d)
	if err != nil {
		return 0, false
	}
	if key == "" {
		return balanceOf(d)
	}
	// A single denomination query avoids combining pages from different blocks.
	d, err = query("query", "bank", "balance", addr, "udndr")
	coin := wire.Obj(d["balance"])
	if err != nil || coin["denom"] != "udndr" {
		return 0, false
	}
	return wire.Uint63(coin["amount"])
}

var coinDenom = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9/:._-]{2,127}$`)

func balanceOf(d wire.Object) (int64, bool) {
	coins, present := d["balances"]
	list, ok := coins.([]any)
	if present && !ok {
		return 0, false
	}
	// AllBalances omits an empty coin list. Never infer a balance from a partial page.
	raw, paged := d["pagination"]
	if paged {
		page := wire.Obj(raw)
		total, valid := wire.ZeroUint(page, "total")
		if page == nil || !valid || total != 0 && total != uint64(len(list)) {
			return 0, false
		}
		for _, key := range []string{"next_key", "nextKey"} {
			if next := page[key]; next != nil && next != "" {
				return 0, false
			}
		}
	} else if !present {
		return 0, false
	}
	var balance int64
	found := false
	for _, coin := range list {
		row := wire.Obj(coin)
		denom := wire.Text(row["denom"])
		if !coinDenom.MatchString(denom) {
			return 0, false
		}
		if denom == "udndr" {
			n, ok := wire.Uint63(row["amount"])
			if !ok || found {
				return 0, false
			}
			balance, found = n, true
		} else if !digitsOnly.MatchString(wire.Text(row["amount"])) {
			return 0, false
		}
	}
	return balance, true
}

// MinStake is min_stake read from the chain, never a local constant: the value read, 0 when the params
// document was read and carries none, and ok false when it was not read.
func MinStake(c *chaincli.Chain) (int64, bool) {
	args := []string{"query", "jobs", "params", "--output", "json"}
	args = append(append(args, c.NodeFlags()...), "--")
	out, _, err := chaincli.Command("", args...)
	if err != nil {
		return 0, false
	}
	d, err := wire.Parse([]byte(out))
	if err != nil {
		return 0, false
	}
	p := wire.Obj(d["params"])
	if p == nil {
		return 0, false
	}
	return wire.ZeroUint63(p, "min_stake")
}
