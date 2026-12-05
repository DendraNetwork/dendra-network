package identity

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// The three states of a registry reading (miner.py::`PRESENT`, `ABSENT`, `UNREAD`).
const (
	RegistryPresent = "present"
	RegistryAbsent  = "absent"
	RegistryUnread  = "unread"
)

// Registration is one miner's registry record as read: the state and, when present, its fields. Inside a
// record that was read an absent string is "" and an absent number 0 (proto3 omits zeros).
type Registration struct {
	State                                           string
	Creator, Operator, Region, EncPubkey, VRFPubkey string
	// PayoutAddress is the address the chain pays this miner's income to; "" pays the operator
	// (x/jobs/keeper/payee.go::PayeeOf).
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

// pyInt is Python's int(x or 0) on a field of a JSON record: an integer, or digits in a string, with
// surrounding whitespace allowed as Python allows it.
func pyInt(v any) (int64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	case json.Number:
		n, err := strconv.ParseInt(string(x), 10, 64)
		return n, err == nil
	case string:
		if x == "" {
			return 0, true
		}
		n, err := strconv.ParseInt(strings.TrimSpace(strings.ReplaceAll(x, "_", "")), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return ""
	}
	return fmt.Sprint(v)
}

var notFound = regexp.MustCompile(`^(?:Error: )?rpc error: code = NotFound\b`)

// Registry reads the record of mid in the chain's miner registry, three states, never two
// (miner.py::registry_record): present with its fields, absent when the chain answers NotFound, its
// own word for "no such miner", and unread for anything else. The Python lets a query that fails (a node
// that does not answer) raise out of registry_record, and the daemon stops on it; here it is unread, the
// state the Python's own documentation gives it ("a node that does not answer is never not registered"):
// a named difference of the bench.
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
	m := wire.Obj(d["miner"])
	if m == nil {
		return Registration{State: RegistryUnread, Why: "the answer is not a miner record"}
	}
	stake, ok := pyInt(m["stake"])
	if !ok {
		return Registration{State: RegistryUnread, Why: fmt.Sprintf("stake is not an integer: %v", m["stake"])}
	}
	return Registration{State: RegistryPresent, Creator: pyStr(m["creator"]), Operator: pyStr(m["operator"]),
		Region: pyStr(m["region"]), EncPubkey: pyStr(m["enc_pubkey"]), VRFPubkey: pyStr(m["vrf_pubkey"]),
		PayoutAddress: pyStr(m["payout_address"]), Stake: stake}
}

// IdentityMismatchText is the notice of a chain that records another key as the operator of mid
// (miner.py::identity_mismatch_text).
func IdentityMismatchText(mid, operator, addr, slot, creator, region string) string {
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
	who := creator
	if who == "" {
		who = "its creator, as dendrad query jobs get-miner " + mid + " names it"
	}
	mine := ""
	if creator != "" && strings.EqualFold(creator, addr) {
		mine = "\n             That creator is this machine's key: this machine can sign it."
	}
	if region == "" {
		region = "<its region>"
	}
	return fmt.Sprintf("[daemon] IDENTITY MISMATCH: '%s' is registered on-chain for the operator\n         %s\n         but this machine signs with\n         %s\n         -> the chain will refuse every commit (unauthorized). Two ways out:\n         (a) the key that registered %s (%s) names this machine's key the operator:\n             dendrad tx jobs update-miner %s %s %s 0 --from <that key>\n             (a stake of 0 leaves the bond as it is)%s\n         (b) restore the original key of %s into %s.\n         A new identifier is not a way out: the chain derives the identifier from the key, so the\n         key in %s keeps '%s'.",
		mid, operator, addr, mid, who, mid, addr, region, mine, operator, where, where, mid)
}

// CheckOperator compares the operator the chain records for mid with this machine's key: "mismatch",
// "ok", or said unchanged when nothing was read (miner.py::check_operator). The notice is printed
// once per change; the state goes into the state document as identity_mismatch.
// read is false when nothing was read, and the state document then keeps what it had.
func CheckOperator(r Registration, mid, addr, slot, said string, log io.Writer) (state string, mismatch map[string]string, read bool) {
	if r.State != RegistryPresent || r.Operator == "" {
		return said, nil, false
	}
	if !strings.EqualFold(r.Operator, addr) {
		if said != "mismatch" {
			logf(log, "%s", IdentityMismatchText(mid, r.Operator, addr, slot, r.Creator, r.Region))
		}
		return "mismatch", map[string]string{"operator": r.Operator, "address": addr}, true
	}
	if said == "mismatch" {
		logf(log, "[daemon] %s: the chain records this machine's key (%s) as its operator again; its commits are accepted.", mid, addr)
	}
	return "ok", nil, true
}

// The states of the encryption key compared with the anchored one (miner.py::ENC_OK, ENC_MISMATCH,
// ENC_UNANCHORED).
const (
	EncOK         = "ok"
	EncMismatch   = "mismatch"
	EncUnanchored = "unanchored"
)

// EncKey is the encryption key reading the state document keeps (enc_key).
type EncKey struct {
	State, Anchored, Local string
}

// CheckEncKey compares the anchored encryption key with this node's: a record read decides, and an empty
// enc_pubkey in it means no key anchored; no record keeps said, since an unread key is neither a match nor
// a mismatch (miner.py::check_enc_key). The rotation is never made here.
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
		rotate := strings.TrimRight(fmt.Sprintf("dendrad tx jobs rotate-miner-keys %s --new-enc-pubkey %s --from %s %s", mid, local, mid, keyringFlags), " ")
		switch {
		case state == EncMismatch:
			logf(log, "[daemon] encryption key mismatch for %s: the chain anchors the encryption key\n         %s\n         and this node decrypts with\n         %s\n         Every request is sealed to the anchored key, so this node can open none of them, and no\n         availability proof is sent while the two differ. Two ways out, never taken for you:\n         (a) the anchored key's file still exists (another volume, a backup): put it back as\n             %s.sk in this node's key directory and restart;\n         (b) it is lost for good: anchor this node's key, from inside the miner container --\n             %s", mid, anchored, local, mid, rotate)
		case state == EncUnanchored:
			logf(log, "[daemon] no encryption key anchored on chain for %s: a client that requires the anchored key\n         (the default) seals no request to this miner. One command anchors this node's key, from\n         inside the miner container --\n           %s", mid, rotate)
		case said == EncMismatch:
			logf(log, "[daemon] %s: the chain anchors this node's encryption key again; availability proofs resume.", mid)
		}
	}
	return state, &EncKey{State: state, Anchored: anchored, Local: local}
}

// VRFKeyNotice is what to say at start about the VRF key, from the key this node holds (vpk, "" when none)
// and the one the chain anchors (onchain, nil when it was not read); "" when there is nothing to say, and
// always when nothing was read (miner.py::vrf_key_notice).
func VRFKeyNotice(mid, vpk string, onchain *string) string {
	if onchain == nil {
		return ""
	}
	if *onchain == "" {
		if vpk != "" {
			return fmt.Sprintf("[daemon] NO VRF KEY anchored on chain for %s, though this node holds one.\n         Availability proofs are refused under verification_mode=1 until it is\n         anchored, and re-registration will not do it. One command:\n           dendrad tx jobs rotate-miner-keys %s --new-vrf-pubkey %s", mid, mid, vpk)
		}
		return "[daemon] NO VRF KEY, on-chain or locally (dendra-vrf not found in this image).\n         This miner serves jobs normally but can never prove availability, and is\n         paid no availability share. Rebuild the image so it ships dendra-vrf, restart,\n         then anchor the key this node will generate."
	}
	if vpk != "" && strings.ToLower(strings.TrimSpace(*onchain)) != strings.ToLower(strings.TrimSpace(vpk)) {
		return fmt.Sprintf("[daemon] VRF key mismatch for %s: the chain has one key anchored, this node holds\n         another. Availability proofs are produced with the local key and verified\n         against the anchored one, so every one of them is refused. One command:\n           dendrad tx jobs rotate-miner-keys %s --new-vrf-pubkey %s", mid, mid, vpk)
	}
	return ""
}

// AnchoredVRF is the vrf_pubkey anchored for a record read, or nil when no record was read
// (miner.py::miner_vrf_onchain).
func AnchoredVRF(r Registration) *string {
	if r.State != RegistryPresent {
		return nil
	}
	v := r.VRFPubkey
	return &v
}

// Balance is the udndr held by addr: the amount read, 0 when the answer was read and names no udndr
// (proto3 omits an empty balance), and ok false when nothing was read (miner.py::bal_token).
func Balance(c *chaincli.Chain, addr string) (int64, bool) {
	args := append([]string{"query", "bank", "balances", addr, "--output", "json"}, c.NodeFlags()...)
	out, _, err := chaincli.Command("", args...)
	if err != nil {
		return 0, false
	}
	d, err := wire.Parse([]byte(out))
	if err != nil {
		return 0, false
	}
	coins, present := d["balances"]
	if !present || coins == nil {
		return 0, true
	}
	list, ok := coins.([]any)
	if !ok {
		if s, isStr := coins.(string); isStr && s == "" {
			return 0, true
		}
		if m, isObj := coins.(map[string]any); isObj && len(m) == 0 {
			return 0, true
		}
		return 0, false
	}
	for _, c := range list {
		if row := wire.Obj(c); row != nil && row["denom"] == "udndr" {
			n, ok := pyInt(row["amount"])
			return n, ok
		}
	}
	return 0, true
}

// MinStake is min_stake read from the chain, never a local constant: the value read, 0 when the params
// document was read and carries none, and ok false when it was not read (miner.py::chain_min_stake).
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
	return pyInt(p["min_stake"])
}
