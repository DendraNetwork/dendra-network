package config

import (
	"regexp"
	"strconv"

	"github.com/cosmos/cosmos-sdk/types/bech32"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// PayoutAddressWhy is "" when addr is a payout address the chain records, else why not. It is the chain's rule
// (x/jobs/keeper/msg_server_miner.go::payoutAccount and ::payeeAccount): an address of this chain in its canonical
// spelling, whose checksum holds, of the 20 bytes of a key or the 32 of a derived account, and no module account
// (x/jobs/types/payee.go::ModuleAccountAt). The checksum is what makes an address one character off a refusal
// instead of pay sent to an account nobody holds. deploy/mainnet-miner/install.sh::payout_check applies the same
// rule before anything is written; config/payout_test.go::TestInstallerAndMinerAgreeOnTheWallet compares the two.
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

// OwnerAddressWhy is "" when addr can own a miner, else why not: an address the chain records (PayoutAddressWhy)
// that is the 20 bytes of a key, since the owner signs the registration and a derived account of 32 bytes holds no
// key. deploy/mainnet-miner/install.sh applies the same rule to --owner (payout_check, then the length).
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

// ShownWallet is how a refused wallet value is printed: itself when it is written like an address, so that the
// operator sees which address was refused, else a mention that it is not printed. A recovery phrase or a private key
// pasted in the wrong field is never written like an address, so a refusal never prints one
// (deploy/mainnet-miner/install.sh applies the same rule to --wallet).
func ShownWallet(v string) string {
	if addressShaped.MatchString(v) {
		return v
	}
	return "(the value is not printed: it is not written like an address; if a recovery phrase or a key was given, treat it as exposed and move what it holds)"
}
