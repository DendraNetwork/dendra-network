package main

import (
	"fmt"
	"io"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
)

// payoutOf validates the owner's address before using it as a fallback payee.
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
