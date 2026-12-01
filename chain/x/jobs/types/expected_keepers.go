package types

import (
	"context"

	"cosmossdk.io/core/address"
	sdk "github.com/cosmos/cosmos-sdk/types"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// AuthKeeper defines the expected interface for the Auth module.
type AuthKeeper interface {
	AddressCodec() address.Codec
	GetAccount(context.Context, sdk.AccAddress) sdk.AccountI // only used for simulation
}

// BankKeeper defines the expected interface for the Bank module.
type BankKeeper interface {
	SpendableCoins(context.Context, sdk.AccAddress) sdk.Coins
	// account-to-account transfer (direct Dendra payments: settle-pay)
	SendCoins(context.Context, sdk.AccAddress, sdk.AccAddress, sdk.Coins) error
	// H3, escrow: deposit into the module account and pay out from the module.
	// The "jobs" module account already exists (declared in app/app_config.go, not blocked); these
	// methods are provided by the real bank keeper, so the interface is satisfied without touching app.go.
	SendCoinsFromAccountToModule(context.Context, sdk.AccAddress, string, sdk.Coins) error
	SendCoinsFromModuleToAccount(context.Context, string, sdk.AccAddress, sdk.Coins) error
	// The validators' share of a job leaves `jobs` for fee_collector at finality, and
	// x/distribution pays it to whoever stakes. Provided by the real bank keeper like the two above.
	SendCoinsFromModuleToModule(context.Context, string, string, sdk.Coins) error
	// deflation: a real soft burn from the module's escrow (jobs holds the Burner permission).
	BurnCoins(context.Context, string, sdk.Coins) error
}

// EmissionKeeper pays out real coins from the emission pools. x/emission implements it; PayWork and
// PayAvail return the amount actually paid, bounded by the pool and by the module account's balance.
type EmissionKeeper interface {
	// Phase 1a, work: pay the work subsidy from the WorkPool.
	PayWork(ctx context.Context, recipient sdk.AccAddress, amt uint64) (uint64, error)
	// Phase 1b, availability: pay from the AvailPool and read its balance (budget sizing).
	PayAvail(ctx context.Context, recipient sdk.AccAddress, amt uint64) (uint64, error)
	AvailPoolBalance(ctx context.Context) (uint64, error)
	// Epoch 16: count the judges' fees x/jobs has just sent to the emission module account, so that
	// they wait there for the judges instead of being swept into the Reserve.
	AddJudgeFees(ctx context.Context, amt uint64) error
	// Epoch 16, R169: the emission epoch and whether GPU presence is paid, which MsgUpdateParams of this
	// module checks its availability cadence against (CheckPresenceCadence).
	PresenceEpochBlocks(ctx context.Context) (epochBlocks uint64, gpuPaid bool, err error)
	// PresenceWindowStart is the height the current presence window opened at, the last emission epoch,
	// paid or not: the count of challenges passed restarts with it (keeper/presence_source.go).
	PresenceWindowStart(ctx context.Context) (uint64, error)
}

// ModelRegistryKeeper reads the model registry. Whether a model is active is computed from its heights
// (`x/modelregistry/types/model.go::Model.ActiveAt`); a read failure answers "not found".
type ModelRegistryKeeper interface {
	// IsActiveAt returns the model `id` when it is active at `height`.
	IsActiveAt(ctx context.Context, id string, height int64) (modelregistrytypes.Model, bool)
	// UsableForJob returns the model `id` when a job anchored at `freeze` may be served on it: active at
	// the anchor and never revoked.
	UsableForJob(ctx context.Context, id string, freeze int64) (modelregistrytypes.Model, bool)
	// CurrentOfKind returns the judge or embedding model in force at `height`.
	CurrentOfKind(ctx context.Context, kind modelregistrytypes.ModelKind, height int64) (modelregistrytypes.Model, bool)
	// Declarable reports whether a miner may list `id` among the models it serves at `height`.
	Declarable(ctx context.Context, id string, height int64) bool
	// GetModel returns the record of `id`, whatever its heights.
	GetModel(ctx context.Context, id string) (modelregistrytypes.Model, bool)
}

// ParamSubspace defines the expected Subspace interface for parameters.
type ParamSubspace interface {
	Get(context.Context, []byte, interface{})
	Set(context.Context, []byte, interface{})
}
