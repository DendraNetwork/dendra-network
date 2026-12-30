package config

import (
	"regexp"
	"strconv"

	"github.com/cosmos/cosmos-sdk/types/bech32"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// PayoutAddressWhy checks a payout address against the chain's acceptance rules.
func PayoutAddressWhy(addr string) string {
	hrp, raw, err := bech32.DecodeAndConvert(addr)
	if err != nil || hrp != "dendra" {
		return "not a dendra1 address (its checksum does not hold, or it is of another chain)"
	}
	again, err := bech32.ConvertAndEncode("dendra", raw)
	if err != nil || again != addr {
		return "not written in its canonical form (lowercase dendra1...)"
	}
	if len(raw) != 20 && len(raw) != 32 {
		return "not an account address: it holds " + strconv.Itoa(len(raw)) + " bytes, and an account holds 20 or 32"
	}
	if name, isModule := jobstypes.ModuleAccountAt(raw); isModule {
		return "the account of module " + name + ", which the chain never pays a miner"
	}
	return ""
}

// OwnerAddressWhy requires a key address because the owner must sign registration.
func OwnerAddressWhy(addr string) string {
	if why := PayoutAddressWhy(addr); why != "" {
		return why
	}
	if _, raw, _ := bech32.DecodeAndConvert(addr); len(raw) != 20 {
		return "the address of a derived account, which holds no key and cannot sign the registration"
	}
	return ""
}

// addressShaped is the spelling of a dendra1 address: the prefix and characters of the bech32 alphabet only.
var addressShaped = regexp.MustCompile(`^dendra1[02-9ac-hj-np-z]{1,100}$`)

// ShownWallet hides malformed addresses because the operator may have pasted a secret.
func ShownWallet(v string) string {
	if addressShaped.MatchString(v) {
		return v
	}
	return "(the value is not printed: it is not written like an address; if a recovery phrase or a key was given, treat it as exposed and move what it holds)"
}
