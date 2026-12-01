package keeper

import "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"

// PayeeOf is the account a miner's income is paid to: the payout address its Creator declared, or its operator
// when none is declared. Every site of this module that credits a miner pays this
// account: job pay (Payout, SettlePay, SettleSemantic, releaseHeld), the work subsidy (ClaimSubsidy) and the
// availability share (payAvailability). The bond is not income: its refund goes to the Creator. A stolen
// operator key still signs for the miner, and no longer receives its pay once a payout address is declared.
func PayeeOf(m types.Miner) string {
	if m.PayoutAddress != "" {
		return m.PayoutAddress
	}
	return m.Operator
}
