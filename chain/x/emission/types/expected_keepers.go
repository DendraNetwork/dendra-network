package types

import (
	"context"

	"cosmossdk.io/core/address"
	sdk "github.com/cosmos/cosmos-sdk/types"
	stakingtypes "github.com/cosmos/cosmos-sdk/x/staking/types"
)

// AuthKeeper defines the expected interface for the Auth module.
type AuthKeeper interface {
	AddressCodec() address.Codec
	GetAccount(context.Context, sdk.AccAddress) sdk.AccountI // only used for simulation
	// Methods imported from account should be defined here
}

// BankKeeper defines the expected interface for the Bank module.
type BankKeeper interface {
	SpendableCoins(context.Context, sdk.AccAddress) sdk.Coins
	// Move the released amount out of the emission module account.
	SendCoinsFromModuleToModule(ctx context.Context, senderModule, recipientModule string, amt sdk.Coins) error
	// Pay the work flow (WorkPool) to a miner account in real coins.
	SendCoinsFromModuleToAccount(ctx context.Context, senderModule string, recipientAddr sdk.AccAddress, amt sdk.Coins) error
	// Demand signal: total supply of a denom. Fee burns lower it, which is what makes the counter
	// non-recoverable.
	GetSupply(ctx context.Context, denom string) sdk.Coin
}

// StakingKeeper is what the presence model reads of x/staking to pay validators and delegators.
type StakingKeeper interface {
	GetBondedValidatorsByPower(ctx context.Context) ([]stakingtypes.Validator, error)
	GetValidatorDelegations(ctx context.Context, valAddr sdk.ValAddress) ([]stakingtypes.Delegation, error)
	ValidatorAddressCodec() address.Codec
	// Read by the validator gate.
	GetDelegation(ctx context.Context, delAddr sdk.AccAddress, valAddr sdk.ValAddress) (stakingtypes.Delegation, error)
	GetAllValidators(ctx context.Context) ([]stakingtypes.Validator, error)
}

// DistributionKeeper names the account a delegator's rewards go to: the withdraw address it set, or
// the delegator itself when it set none. Validator and delegator presence is paid there.
type DistributionKeeper interface {
	GetDelegatorWithdrawAddr(ctx context.Context, delAddr sdk.AccAddress) (sdk.AccAddress, error)
}

// GPUPresence is one identity that earned GPU presence over an epoch, with the own stake that counts
// for it: the smallest own stake it held over the epoch, in udndr. PassedPpm is the part of the epoch it
// earned, in millionths (FullPresencePpm is all of it): the share of availability challenges it passed
// (R169). 0 earns nothing.
type GPUPresence struct {
	Address   sdk.AccAddress
	OwnStake  uint64
	PassedPpm uint64
}

// FullPresencePpm is a whole epoch of GPU presence, in millionths.
const FullPresencePpm = 1_000_000

// PresenceSource lists, at the end of an emission epoch, who earned GPU presence over the blocks
// (fromHeight, toHeight]. Eligibility (online, assigned work or a control task in the epoch, stake at
// least the minimum, jobs above the minimum job) and the share of the epoch earned are the source's to
// decide; the rate, the cap and the decay are this module's. x/jobs implements it; until it is wired,
// GPU presence pays nothing and every epoch says so in its event.
//
// CheckEpochBlocks says whether the source can measure an emission epoch of epochBlocks blocks with GPU
// presence paid; MsgUpdateParams of this module asks it before it accepts such an epoch.
type PresenceSource interface {
	GPUPresence(ctx context.Context, fromHeight, toHeight uint64) ([]GPUPresence, error)
	CheckEpochBlocks(ctx context.Context, epochBlocks uint64) error
}

// PayeeResolver names the account a miner is paid at: its payout address, or its operator when it set
// none. Every credit of this module that pays a miner goes through it, never through the miner's
// operator field. x/jobs provides it; until it is wired, GPU presence pays nothing and says so.
type PayeeResolver interface {
	PayeeOf(ctx context.Context, miner sdk.AccAddress) (sdk.AccAddress, error)
}

// JudgeSeat is what one judge earned since the last epoch: the account it is paid at and its shares
// (seats revealed in time, multiplied by its weight in weighted mode).
type JudgeSeat struct {
	Payee  sdk.AccAddress
	Shares uint64
	// MinerId is the judge, and Held says that the open phase holds part of its seat pay (R272 (3), R273 a):
	// such a seat is paid apart, through JudgePaySource.PayJudgeSeat, which holds that part in x/jobs. A seat
	// not held is paid by this module, merged with the other seats of its payee, as before.
	MinerId string
	Held    bool
}

// JudgePaySource is the judges' side of each presence epoch (x/jobs): the seats earned since the last
// call, after which they are forgotten. One clock for every judge, this module's epoch. Until it is
// wired the judges' fees wait in JudgeFees and nobody is paid.
type JudgePaySource interface {
	TakeJudgeSeats(ctx context.Context) ([]JudgeSeat, error)
	// TakeUnwoundDues (G90) is what the honest primaries of unwound audits are owed since the last
	// call, in udndr, paid from the Reserve under the single outflow cap; then forgotten.
	TakeUnwoundDues(ctx context.Context) ([]UnwoundDue, error)
	// PayJudgeSeat pays amt, the seat pay of a held seat (JudgeSeat.Held), out of the module account
	// fromModule: the part the open phase holds goes to x/jobs and waits there as held pay of the judge, the
	// rest to payee. Either both move or nothing does and the error is returned; this module then keeps the
	// amount, as for a refused transfer.
	PayJudgeSeat(ctx context.Context, fromModule, minerID string, payee sdk.AccAddress, amt uint64) error
}

// UnwoundDue is what one honest primary of an unwound audit is owed (G90), and where it is paid.
type UnwoundDue struct {
	Payee  sdk.AccAddress
	Amount uint64
}

// ParamSubspace defines the expected Subspace interface for parameters.
type ParamSubspace interface {
	Get(context.Context, []byte, interface{})
	Set(context.Context, []byte, interface{})
}
