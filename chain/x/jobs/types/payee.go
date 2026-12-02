package types

import (
	"github.com/cosmos/cosmos-sdk/types/bech32"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

// ChainModuleAccounts names every module account the application declares (app/app_config.go,
// moduleAccPerms). A payout address may be none of them: pay sent to the emission module would sit beside the
// reserve and break the balance identity RunEpoch checks, and a blocked module refuses the transfer, which
// leaves the miner unpaid. TestChainModuleAccountsAreTheApplications in app fails when the two lists differ.
var ChainModuleAccounts = []string{
	"fee_collector", "distribution", "bonded_tokens_pool", "not_bonded_tokens_pool", "gov", "transfer", "interchainaccounts",
	ModuleName, "emission",
}

// ModuleAccountAt names the module account at these address bytes, if one of ChainModuleAccounts is there.
func ModuleAccountAt(bz []byte) (string, bool) {
	for _, name := range ChainModuleAccounts {
		if string(authtypes.NewModuleAddress(name)) == string(bz) {
			return name, true
		}
	}
	return "", false
}

// ModuleAccountOf is ModuleAccountAt for a bech32 address of any prefix: a genesis is validated before the
// app sets its prefix. An address that does not decode names no module.
func ModuleAccountOf(addr string) (string, bool) {
	_, bz, err := bech32.DecodeAndConvert(addr)
	if err != nil {
		return "", false
	}
	return ModuleAccountAt(bz)
}
