package app

import (
	"errors"

	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	authtypes "github.com/cosmos/cosmos-sdk/x/auth/types"
	vestingexported "github.com/cosmos/cosmos-sdk/x/auth/vesting/exported"
	vestingtypes "github.com/cosmos/cosmos-sdk/x/auth/vesting/types"
)

// The vesting pockets of the mainnet genesis (startup, team, treasury) are periodic vesting accounts, written by
// the mainnet genesis builder (genesis_mainnet.go::vestingPocketAccount). x/bank enforces their lock by itself: a send
// spends at most the balance less LockedCoins at the block time (x/bank/keeper/send.go, subUnlockedCoins).
//
// Only that account type is registered, and by hand. x/auth/vesting is not wired: its RegisterInterfaces also
// registers MsgCreateVestingAccount, MsgCreatePermanentLockedAccount and their message service, so with this
// registration alone no account can be made to vest after the genesis, and the module's message server stays out
// of the binary. TestOnlyThePeriodicVestingAccountIsKnown fails when another vesting account
// or a vesting message becomes known.

// RegisterLockedAccountTypes registers the periodic vesting account as an account, a genesis account and a
// vesting account. AppConfig invokes it, so the node and the command line know the same types.
func RegisterLockedAccountTypes(registry codectypes.InterfaceRegistry) error {
	if registry == nil {
		return errors.New("no interface registry to register the periodic vesting account in")
	}
	registry.RegisterInterface("cosmos.vesting.v1beta1.VestingAccount", (*vestingexported.VestingAccount)(nil),
		&vestingtypes.PeriodicVestingAccount{})
	registry.RegisterImplementations((*sdk.AccountI)(nil), &vestingtypes.PeriodicVestingAccount{})
	registry.RegisterImplementations((*authtypes.GenesisAccount)(nil), &vestingtypes.PeriodicVestingAccount{})
	return nil
}
