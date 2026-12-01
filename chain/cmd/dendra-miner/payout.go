package main

import (
	"fmt"
	"io"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
)

// payoutOf is the payout_address the kit writes (F27): the wallet setting; without one, in
// owner mode, the owner, since the owner holds the bond and only it can change the payout; else "", and the chain pays
// this machine's key. The wallet setting was checked by config.Parse; the owner is checked here by the same rule
// (config.PayoutAddressWhy), and one the chain would refuse as a payout is not written; that is logged.
func payoutOf(wallet, owner string, log io.Writer) string {
	if wallet != "" || owner == "" {
		return wallet
	}
	if why := config.PayoutAddressWhy(owner); why != "" {
		fmt.Fprintf(log, "[daemon] the owner %s is not written as the payout address (%s): the chain pays the operator, this machine's key.\n", owner, why)
		return ""
	}
	return owner
}
