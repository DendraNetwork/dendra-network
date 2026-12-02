package identity

import (
	"crypto/sha256"
	"fmt"
	"io"
	"strings"

	"github.com/cosmos/cosmos-sdk/types/bech32"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// MinerID is the identifier the chain derives from an account address: the chain's own function
// (x/jobs/types/miner_id.go::MinerIDForAccount), which modea/miner_id.py::miner_id_for_account mirrors.
func MinerID(address string) (string, error) { return jobstypes.MinerIDForAccount(address) }

// blockedModules are the module accounts the chain refuses to credit
// (final_season_address.py::BLOCKED_MODULES, chain/app/app_config.go blockAccAddrs).
var blockedModules = []string{"fee_collector", "distribution", "bonded_tokens_pool", "not_bonded_tokens_pool", "nft"}

// PayableAddress is "" when addr is an account that can receive a transfer, else why not
// (final_season_address.py::payable_address, which decide_owner applies to the owner).
func PayableAddress(addr string) string {
	hrp, raw, err := bech32.DecodeAndConvert(addr)
	if err != nil || hrp != "dendra" {
		return "not a dendra1... address"
	}
	if len(raw) != 20 && len(raw) != 32 {
		return "not an account address (wrong length)"
	}
	for _, name := range blockedModules {
		sum := sha256.Sum256([]byte(name))
		blocked, _ := bech32.ConvertAndEncode("dendra", sum[:20])
		if strings.ToLower(addr) == blocked {
			return "a module account the chain refuses to credit"
		}
	}
	return ""
}

// RegistryReader reads one miner's registry record; Registry is the chain's.
type RegistryReader func(mid string) Registration

// DecideOwner is the owner this miner runs under ("" = it registers itself), or an *OwnerError
// (miner.py::decide_owner). mid is the identity this start resumed or the name given, addr this
// machine's key. The registry decides when the volume and the setting disagree, because a miner that
// exists on chain is a fact and a setting is a wish; an unread registry decides nothing.
func DecideOwner(mid, addr, configured string, read RegistryReader, log io.Writer) (string, error) {
	configured = strings.TrimSpace(configured)
	if configured != "" {
		if bad := PayableAddress(configured); bad != "" {
			return "", &OwnerError{fmt.Sprintf("DENDRA_MINER_OWNER=%s is not an owner address: %s. A wrong owner is another identity; nothing was renamed, created or registered.", configured, bad)}
		}
		configured = strings.ToLower(configured)
		if configured == strings.ToLower(addr) {
			logf(log, "[daemon] DENDRA_MINER_OWNER names this machine's own key (%s): there is nothing to separate, and this miner registers itself as it does without it.", addr)
			return "", nil
		}
		want, err := MinerID(configured)
		if err != nil {
			return "", &OwnerError{err.Error()}
		}
		if !strings.HasPrefix(mid, "dm1") || mid == want {
			return configured, nil
		}
		r := read(mid)
		switch r.State {
		case RegistryUnread:
			return "", &OwnerError{fmt.Sprintf("this volume's identity %s is not the one %s registers (%s), and the chain cannot be read to say whether %s is registered (%s). Nothing is renamed while that is unknown.", mid, configured, want, mid, r.Why)}
		case RegistryPresent:
			return "", &OwnerError{fmt.Sprintf("this volume's miner %s is registered (owner %s, operator %s), and DENDRA_MINER_OWNER=%s is another identity (%s). Owner mode starts a new identity: leave with deploy/testnet-miner/exit-miner.sh (the stake goes back to %s) and join again with --owner from a new miner-keys volume -- or remove DENDRA_MINER_OWNER from deploy/testnet-miner/.env to keep this miner.",
				mid, orMark(r.Creator), orMark(r.Operator), configured, want, orText(r.Creator, "its owner"))}
		}
		return configured, nil
	}
	own, err := MinerID(addr)
	if err == nil && strings.HasPrefix(mid, "dm1") && mid != own {
		r := read(mid)
		switch r.State {
		case RegistryUnread:
			return "", &OwnerError{fmt.Sprintf("this volume's identity %s is not derived from this machine's key %s, and the chain cannot be read to say who owns it (%s): it may be an owner-mode miner whose DENDRA_MINER_OWNER is missing. Nothing is renamed while that is unknown.", mid, addr, r.Why)}
		case RegistryAbsent:
			return "", &OwnerError{fmt.Sprintf("this volume's identity %s is not derived from this machine's key %s, and the chain does not register it -- the identity of an owner-mode miner its owner has not registered yet, with DENDRA_MINER_OWNER missing from deploy/testnet-miner/.env, reads exactly like this. Nothing was renamed, created or registered. Either write the owner back (DENDRA_MINER_OWNER=<owner address> in deploy/testnet-miner/.env, or bash deploy/join.sh --owner <owner address>), or, to give that identity up and let this machine's key register a miner of its own, remove the file %s from the miner's key directory and start again.", mid, addr, ResolvedIdentityName)}
		}
		if r.State == RegistryPresent && strings.EqualFold(r.Operator, addr) && r.Creator != "" && !strings.EqualFold(r.Creator, addr) {
			logf(log, "[daemon] OWNER MODE (read from the chain): %s is owned by %s and operated by this machine's key. DENDRA_MINER_OWNER is missing from the kit's .env; this start keeps the identity. Write it back: DENDRA_MINER_OWNER=%s in deploy/testnet-miner/.env, or bash deploy/join.sh --owner %s.", mid, r.Creator, r.Creator, r.Creator)
			return strings.ToLower(r.Creator), nil
		}
	}
	return "", nil
}

func orMark(s string) string { return orText(s, "?") }

func orText(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

// Align returns the identifier the chain will accept, renaming the keyring key to match
// (miner.py::align_identity). The chain derives it from the key that signs create-miner: this
// machine's key, or in owner mode the owner's address. It runs before any key file is named after the
// identifier. It never guesses: when the derivation fails, or the derived name is taken by another address,
// or the rename does not read back, it keeps the current name and says why.
func (k *Keyring) Align(name, addr, owner string, log io.Writer) string {
	from := owner
	if from == "" {
		from = addr
	}
	expected, err := MinerID(from)
	if err != nil {
		logf(log, "[daemon] cannot derive the on-chain identifier (%v).\n         Keeping '%s'. If the chain refuses the registration, this is why.", err, name)
		return name
	}
	if name == expected {
		return name
	}
	show := func() string {
		_, out, stderr := k.run("", append([]string{"keys", "show", expected, "-a"}, k.Flags()...)...)
		return addressPattern.FindString(out + stderr)
	}
	if m := show(); m != "" && m != addr {
		logf(log, "[daemon] refusing to adopt the derived identifier %s: a key of that name already\n         exists in this keyring and holds a different address (%s).\n         Keeping '%s'. Resolve the keyring by hand before restarting.", expected, m, name)
		return name
	} else if m != "" {
		logf(log, "[daemon] on-chain identity is %s (key already present); adopting it.", expected)
		return expected
	}
	_, out, stderr := k.run("", append([]string{"keys", "rename", name, expected, "-y"}, k.Flags()...)...)
	if show() != "" {
		tail := ")"
		if owner != "" {
			tail = "; the signer of create-miner is the owner " + owner + ")"
		}
		logf(log, "[daemon] identity aligned with the chain: '%s' -> %s\n         (the chain derives the miner id from the signer address and refuses any other%s", name, expected, tail)
		return expected
	}
	said := out + stderr
	if len(said) > 200 {
		said = said[:200]
	}
	logf(log, "[daemon] could not rename the keyring key '%s' -> '%s': %s\n         Keeping '%s'; the registration will be refused until this is fixed.", name, expected, said, name)
	return name
}
