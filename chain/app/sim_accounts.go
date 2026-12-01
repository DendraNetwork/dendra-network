package app

import (
	"github.com/cosmos/cosmos-sdk/types/module"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
)

// randomBaseGenesisAccounts returns the simulation's genesis accounts, all of them plain BaseAccounts.
//
// Epoch 14 removed x/auth/vesting from the application. The SDK's default generator
// (`authsims.RandomGenesisAccounts`) turns about half of the unbonded simulated accounts into vesting
// and delayed vesting accounts, whose type URLs this application does not register, and the simulation then
// panics at genesis with `unable to resolve type URL /cosmos.vesting.v1beta1.ContinuousVestingAccount`
// before the first block. The one vesting account this network holds is the periodic vesting account of the
// mainnet genesis pockets (locked_accounts.go), which only that genesis writes.
func randomBaseGenesisAccounts(simState *module.SimulationState) authtypes.GenesisAccounts {
	accs := make(authtypes.GenesisAccounts, len(simState.Accounts))
	for i, acc := range simState.Accounts {
		accs[i] = authtypes.NewBaseAccountWithAddress(acc.Address)
	}
	return accs
}
