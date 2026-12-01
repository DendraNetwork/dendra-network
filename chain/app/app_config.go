package app

import (
	_ "github.com/DendraNetwork/dendra-network/chain/x/emission/module"
	emissionmoduletypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	_ "github.com/DendraNetwork/dendra-network/chain/x/jobs/module"
	jobsmoduletypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	_ "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/module"
	modelregistrymoduletypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"

	runtimev1alpha1 "cosmossdk.io/api/cosmos/app/runtime/v1alpha1"
	appv1alpha1 "cosmossdk.io/api/cosmos/app/v1alpha1"
	authmodulev1 "cosmossdk.io/api/cosmos/auth/module/v1"
	authzmodulev1 "cosmossdk.io/api/cosmos/authz/module/v1"
	bankmodulev1 "cosmossdk.io/api/cosmos/bank/module/v1"
	consensusmodulev1 "cosmossdk.io/api/cosmos/consensus/module/v1"
	distrmodulev1 "cosmossdk.io/api/cosmos/distribution/module/v1"
	epochsmodulev1 "cosmossdk.io/api/cosmos/epochs/module/v1"
	evidencemodulev1 "cosmossdk.io/api/cosmos/evidence/module/v1"
	feegrantmodulev1 "cosmossdk.io/api/cosmos/feegrant/module/v1"
	genutilmodulev1 "cosmossdk.io/api/cosmos/genutil/module/v1"
	govmodulev1 "cosmossdk.io/api/cosmos/gov/module/v1"
	slashingmodulev1 "cosmossdk.io/api/cosmos/slashing/module/v1"
	stakingmodulev1 "cosmossdk.io/api/cosmos/staking/module/v1"
	txconfigv1 "cosmossdk.io/api/cosmos/tx/config/v1"
	upgrademodulev1 "cosmossdk.io/api/cosmos/upgrade/module/v1"
	"cosmossdk.io/depinject/appconfig"
	"github.com/cosmos/cosmos-sdk/runtime"
	_ "github.com/cosmos/cosmos-sdk/x/auth/tx/config" // import for side-effects
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	"github.com/cosmos/cosmos-sdk/x/authz"
	_ "github.com/cosmos/cosmos-sdk/x/authz/module" // import for side-effects
	_ "github.com/cosmos/cosmos-sdk/x/bank"         // import for side-effects
	banktypes "github.com/cosmos/cosmos-sdk/x/bank/types"
	_ "github.com/cosmos/cosmos-sdk/x/consensus" // import for side-effects
	consensustypes "github.com/cosmos/cosmos-sdk/x/consensus/types"
	_ "github.com/cosmos/cosmos-sdk/x/distribution" // import for side-effects
	distrtypes "github.com/cosmos/cosmos-sdk/x/distribution/types"
	_ "github.com/cosmos/cosmos-sdk/x/epochs" // import for side-effects
	epochstypes "github.com/cosmos/cosmos-sdk/x/epochs/types"
	_ "github.com/cosmos/cosmos-sdk/x/evidence" // import for side-effects
	evidencetypes "github.com/cosmos/cosmos-sdk/x/evidence/types"
	"github.com/cosmos/cosmos-sdk/x/feegrant"
	_ "github.com/cosmos/cosmos-sdk/x/feegrant/module" // import for side-effects
	genutiltypes "github.com/cosmos/cosmos-sdk/x/genutil/types"
	_ "github.com/cosmos/cosmos-sdk/x/gov" // import for side-effects
	govtypes "github.com/cosmos/cosmos-sdk/x/gov/types"
	_ "github.com/cosmos/cosmos-sdk/x/slashing" // import for side-effects
	slashingtypes "github.com/cosmos/cosmos-sdk/x/slashing/types"
	_ "github.com/cosmos/cosmos-sdk/x/staking" // import for side-effects
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
	_ "github.com/cosmos/cosmos-sdk/x/upgrade" // import for side-effects
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
	icatypes "github.com/cosmos/ibc-go/v11/modules/apps/27-interchain-accounts/types"
	ibctransfertypes "github.com/cosmos/ibc-go/v11/modules/apps/transfer/types"
	ibcexported "github.com/cosmos/ibc-go/v11/modules/core/exported"
)

// x/group, x/nft, x/circuit and x/params are not wired: x/group of SDK v0.54 ships under a non-production
// licence, x/nft and x/circuit move to the SDK's unmaintained contrib tree, outside its security programme, and
// x/params held only the legacy subspaces that ibc-go v11 no longer takes. No module, client or genesis of this
// network uses them; the mainnet genesis bench refuses a genesis that carries one
// (genesis_retired_modules_test.go).

var (
	moduleAccPerms = []*authmodulev1.ModuleAccountPermission{
		{Account: authtypes.FeeCollectorName},
		{Account: distrtypes.ModuleName},
		{Account: stakingtypes.BondedPoolName, Permissions: []string{authtypes.Burner, stakingtypes.ModuleName}},
		{Account: stakingtypes.NotBondedPoolName, Permissions: []string{authtypes.Burner, stakingtypes.ModuleName}},
		{Account: govtypes.ModuleName, Permissions: []string{authtypes.Burner}},
		{Account: ibctransfertypes.ModuleName, Permissions: []string{authtypes.Minter, authtypes.Burner}},
		{Account: icatypes.ModuleName},
		// Least privilege, with the zero mint enforced by the binary: x/mint is not registered in the app
		// (no module, no governance-mutable params, no Minter account), so the fixed supply does not rest on
		// zeros in the genesis alone. No Dendra module mints or stakes. Only x/jobs burns (the soft burn
		// through BurnCoins), so jobs keeps Burner and the other modules get no permission at all. The only
		// remaining Minter is ibctransfer, which creates IBC vouchers and never native udndr, with one
		// exception: the in-process `testnet` dev tool (cmd/dendrad/cmd/testnet.go), which never runs a real
		// network. x/emission, which releases the pre-allocated Reserve, is the only emission flow, and it
		// does not mint.
		{Account: jobsmoduletypes.ModuleName, Permissions: []string{authtypes.Burner}},
		{Account: emissionmoduletypes.ModuleName, Permissions: []string{}}}

	// blocked account addresses
	blockAccAddrs = []string{
		authtypes.FeeCollectorName,
		distrtypes.ModuleName,
		stakingtypes.BondedPoolName,
		stakingtypes.NotBondedPoolName,
		// We allow the following module accounts to receive funds:
		// govtypes.ModuleName
	}

	// application configuration (used by depinject)
	appConfig = appconfig.Compose(&appv1alpha1.Config{
		Modules: []*appv1alpha1.ModuleConfig{
			{
				Name: runtime.ModuleName,
				Config: appconfig.WrapAny(&runtimev1alpha1.Module{
					AppName: Name,
					// Note: upgrade module is required to be prioritized
					PreBlockers: []string{
						upgradetypes.ModuleName,
						authtypes.ModuleName,
					},
					// During begin block slashing happens after distr.BeginBlocker so that
					// there is nothing left over in the validator fee pool, so as to keep the
					// CanWithdrawInvariant invariant.
					// Note: staking module is required if HistoricalEntries param > 0
					BeginBlockers: []string{
						distrtypes.ModuleName,
						slashingtypes.ModuleName,
						evidencetypes.ModuleName,
						stakingtypes.ModuleName,
						authz.ModuleName,
						epochstypes.ModuleName,
						// ibc modules
						ibcexported.ModuleName,
						// chain modules
						modelregistrymoduletypes.ModuleName, jobsmoduletypes.ModuleName, emissionmoduletypes.ModuleName},
					// x/bank first: SDK v0.54 gives it an EndBlock that finalizes the block's object store
					// accesses, and every application must run it before the other modules (UPGRADING.md, x/bank).
					EndBlockers: []string{
						banktypes.ModuleName,
						govtypes.ModuleName,
						stakingtypes.ModuleName,
						feegrant.ModuleName,
						// chain modules
						modelregistrymoduletypes.ModuleName, jobsmoduletypes.ModuleName, emissionmoduletypes.ModuleName},
					// The following is mostly only needed when ModuleName != StoreKey name.
					OverrideStoreKeys: []*runtimev1alpha1.StoreKeyConfig{
						{
							ModuleName: authtypes.ModuleName,
							KvStoreKey: "acc",
						},
					},
					// Note: The genutils module must occur after staking so that pools are
					// properly initialized with tokens from genesis accounts.
					// Note: The genutils module must also occur after auth so that it can access the params from auth.
					InitGenesis: []string{
						consensustypes.ModuleName,
						authtypes.ModuleName,
						banktypes.ModuleName,
						distrtypes.ModuleName,
						stakingtypes.ModuleName,
						slashingtypes.ModuleName,
						govtypes.ModuleName,
						// Before genutil: the validator gate reads the emission params when the genesis
						// transactions create their validators and delegations.
						emissionmoduletypes.ModuleName,
						genutiltypes.ModuleName,
						evidencetypes.ModuleName,
						authz.ModuleName,
						feegrant.ModuleName,
						upgradetypes.ModuleName,
						epochstypes.ModuleName,
						// ibc modules
						ibcexported.ModuleName,
						ibctransfertypes.ModuleName,
						icatypes.ModuleName,
						// chain modules
						modelregistrymoduletypes.ModuleName, jobsmoduletypes.ModuleName},
				}),
			},
			{
				Name: authtypes.ModuleName,
				Config: appconfig.WrapAny(&authmodulev1.Module{
					Bech32Prefix:                AccountAddressPrefix,
					ModuleAccountPermissions:    moduleAccPerms,
					EnableUnorderedTransactions: true,
					// By default modules authority is the governance module. This is configurable with the following:
					// Authority: "group", // A custom module authority can be set using a module name
					// Authority: "cosmos1cwwv22j5ca08ggdv9c2uky355k908694z577tv", // or a specific address
				}),
			},
			// x/auth/vesting is not wired: no message can make an account vest, so the module's message
			// server, which only added attack surface and was the reason the vulnerability scanner reported
			// GO-2024-2584 as called, is not in the binary. The vesting pockets of the mainnet genesis are
			// periodic vesting accounts that the genesis builder writes; that one account type is registered
			// by hand (locked_accounts.go::RegisterLockedAccountTypes), and x/bank enforces its lock.
			{
				Name: banktypes.ModuleName,
				Config: appconfig.WrapAny(&bankmodulev1.Module{
					BlockedModuleAccountsOverride: blockAccAddrs,
				}),
			},
			{
				Name:   stakingtypes.ModuleName,
				Config: appconfig.WrapAny(&stakingmodulev1.Module{}),
			},
			{
				Name:   slashingtypes.ModuleName,
				Config: appconfig.WrapAny(&slashingmodulev1.Module{}),
			},
			{
				Name: "tx",
				// The ante handler is the project's (ante.go): the SDK chain of decorators with a fee checker
				// that exempts the miners' work messages within their quota.
				Config: appconfig.WrapAny(&txconfigv1.Config{SkipAnteHandler: true}),
			},
			{
				Name:   genutiltypes.ModuleName,
				Config: appconfig.WrapAny(&genutilmodulev1.Module{}),
			},
			{
				Name:   authz.ModuleName,
				Config: appconfig.WrapAny(&authzmodulev1.Module{}),
			},
			{
				Name:   upgradetypes.ModuleName,
				Config: appconfig.WrapAny(&upgrademodulev1.Module{}),
			},
			{
				Name:   distrtypes.ModuleName,
				Config: appconfig.WrapAny(&distrmodulev1.Module{}),
			},
			{
				Name:   evidencetypes.ModuleName,
				Config: appconfig.WrapAny(&evidencemodulev1.Module{}),
			},
			// x/mint is not registered; see the comment on moduleAccPerms.
			{
				Name:   feegrant.ModuleName,
				Config: appconfig.WrapAny(&feegrantmodulev1.Module{}),
			},
			{
				Name:   govtypes.ModuleName,
				Config: appconfig.WrapAny(&govmodulev1.Module{}),
			},
			{
				Name:   consensustypes.ModuleName,
				Config: appconfig.WrapAny(&consensusmodulev1.Module{}),
			},
			{
				Name:   epochstypes.ModuleName,
				Config: appconfig.WrapAny(&epochsmodulev1.Module{}),
			},
			{
				Name:   modelregistrymoduletypes.ModuleName,
				Config: appconfig.WrapAny(&modelregistrymoduletypes.Module{}),
			}, {
				Name:   jobsmoduletypes.ModuleName,
				Config: appconfig.WrapAny(&jobsmoduletypes.Module{}),
			}, {
				Name:   emissionmoduletypes.ModuleName,
				Config: appconfig.WrapAny(&emissionmoduletypes.Module{}),
			}},
	})
)
