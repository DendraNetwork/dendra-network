package keeper

import (
	"context"
	"fmt"

	"cosmossdk.io/collections"
	"cosmossdk.io/core/address"
	corestore "cosmossdk.io/core/store"
	"cosmossdk.io/math"
	"github.com/cosmos/cosmos-sdk/codec"
	sdk "github.com/cosmos/cosmos-sdk/types"

	"github.com/DendraNetwork/dendra-network/chain/x/emission/types"
)

type Keeper struct {
	storeService corestore.KVStoreService
	cdc          codec.Codec
	addressCodec address.Codec
	// Address capable of executing a MsgUpdateParams message.
	// Typically, this should be the x/gov module account.
	authority []byte

	Schema collections.Schema
	Params collections.Item[types.Params]

	// Reserve emission engine: state denominated in udndr.
	// WorkPool and AvailPool are claimable pools (coins held in the module account until their payout).
	// SecurityDistributedTotal is a telemetry accumulator, not a pool: the security coins have already
	// left for the fee_collector (epoch.go, SendCoinsFromModuleToModule) when this counter is
	// incremented, so there is nothing left to claim. A `PaySecurity` that read it as a claimable pool
	// would spend the same coins twice (breaking invariant #3). It was named `SecurityPool` until
	// consensus epoch 15; the name now carries the "already paid out" invariant,
	// and its key bytes are unchanged (types/keys.go).
	Reserve                  collections.Item[uint64]
	WorkPool                 collections.Item[uint64]
	AvailPool                collections.Item[uint64]
	SecurityDistributedTotal collections.Item[uint64]
	LastEpoch                collections.Item[uint64]
	LastSupply               collections.Item[uint64] // udndr supply at the last epoch -> delta = demand (burns)
	// Cumulative payouts of the two claimable pools, the split the Pools query exposes:
	// PayWork and PayAvail add what they send. Absent reads as 0.
	WorkPaidTotal  collections.Item[uint64]
	AvailPaidTotal collections.Item[uint64]
	// State of the presence model (epoch 16). Absent until a genesis or a first presence epoch writes it.
	Presence collections.Item[types.PresenceState]
	// Shares recorded by the validator gate between two staking hooks of one message (validator_gate.go).
	GatePending collections.Map[collections.Pair[sdk.AccAddress, sdk.ValAddress], math.LegacyDec]
	// The judges (epoch 16, judge_pay.go): fees received and not yet paid (counted in the identity),
	// and what the judges were paid, cumulative. Absent reads as 0.
	JudgeFees      collections.Item[uint64]
	JudgePaidTotal collections.Item[uint64]
	// G90: paid to honest primaries of unwound audits from the Reserve, cumulative. Absent reads as 0.
	UnwoundPaidTotal collections.Item[uint64]

	bankKeeper types.BankKeeper
	// Readers of the presence model. The keeper is copied by value into every module that holds it,
	// so they live behind one pointer that all copies share; x/jobs depends on this keeper, which is
	// why its source is attached after construction rather than injected.
	deps *presenceDeps
}

type presenceDeps struct {
	staking types.StakingKeeper
	distr   types.DistributionKeeper
	source  types.PresenceSource
	payee   types.PayeeResolver
	guard   func(context.Context, types.Params) error
	judges  types.JudgePaySource
}

// SetJudgePaySource attaches the module that lists the judges' seats at each epoch (x/jobs).
func (k Keeper) SetJudgePaySource(src types.JudgePaySource) {
	if k.deps.judges != nil {
		panic("emission: judge pay source already set")
	}
	k.deps.judges = src
}

// SetPayeeResolver attaches the resolver of the account each miner is paid at (x/jobs).
func (k Keeper) SetPayeeResolver(r types.PayeeResolver) {
	if k.deps.payee != nil {
		panic("emission: payee resolver already set")
	}
	k.deps.payee = r
}

// SetGovernanceGuard attaches the check MsgUpdateParams runs on params that change how governance
// counts votes. It reads x/staking and x/gov, which is why the application provides it.
func (k Keeper) SetGovernanceGuard(guard func(context.Context, types.Params) error) {
	if k.deps.guard != nil {
		panic("emission: governance guard already set")
	}
	k.deps.guard = guard
}

// SetStakingKeeper attaches x/staking, which validator and delegator presence read. Without it that
// part of the presence model pays nothing and says so.
func (k Keeper) SetStakingKeeper(sk types.StakingKeeper) {
	if k.deps.staking != nil {
		panic("emission: staking keeper already set")
	}
	k.deps.staking = sk
}

// SetDistributionKeeper attaches x/distribution, which names the withdraw address delegator presence
// is paid at. Without it that part of the presence model pays nothing and says so.
func (k Keeper) SetDistributionKeeper(dk types.DistributionKeeper) {
	if k.deps.distr != nil {
		panic("emission: distribution keeper already set")
	}
	k.deps.distr = dk
}

// SetPresenceSource attaches the module that lists GPU presence at each epoch (x/jobs).
func (k Keeper) SetPresenceSource(src types.PresenceSource) {
	if k.deps.source != nil {
		panic("emission: presence source already set")
	}
	k.deps.source = src
}

func NewKeeper(
	storeService corestore.KVStoreService,
	cdc codec.Codec,
	addressCodec address.Codec,
	authority []byte,

	bankKeeper types.BankKeeper,
) Keeper {
	if _, err := addressCodec.BytesToString(authority); err != nil {
		panic(fmt.Sprintf("invalid authority address %s: %s", authority, err))
	}

	sb := collections.NewSchemaBuilder(storeService)

	k := Keeper{
		storeService: storeService,
		cdc:          cdc,
		addressCodec: addressCodec,
		authority:    authority,

		bankKeeper: bankKeeper,
		deps:       &presenceDeps{},
		Params:     collections.NewItem(sb, types.ParamsKey, "params", codec.CollValue[types.Params](cdc)),

		Reserve:                  collections.NewItem(sb, types.ReserveKey, "reserve", collections.Uint64Value),
		WorkPool:                 collections.NewItem(sb, types.WorkPoolKey, "workpool", collections.Uint64Value),
		AvailPool:                collections.NewItem(sb, types.AvailPoolKey, "availpool", collections.Uint64Value),
		SecurityDistributedTotal: collections.NewItem(sb, types.SecurityDistributedTotalKey, "security_distributed_total", collections.Uint64Value),
		LastEpoch:                collections.NewItem(sb, types.LastEpochKey, "lastepoch", collections.Uint64Value),
		LastSupply:               collections.NewItem(sb, types.LastSupplyKey, "lastsupply", collections.Uint64Value),
		WorkPaidTotal:            collections.NewItem(sb, types.WorkPaidTotalKey, "work_paid_total", collections.Uint64Value),
		AvailPaidTotal:           collections.NewItem(sb, types.AvailPaidTotalKey, "avail_paid_total", collections.Uint64Value),
		Presence:                 collections.NewItem(sb, types.PresenceStateKey, "presence_state", codec.CollValue[types.PresenceState](cdc)),
		GatePending: collections.NewMap(sb, types.GatePendingKey, "gate_pending",
			collections.PairKeyCodec(sdk.AccAddressKey, sdk.ValAddressKey), sdk.LegacyDecValue),
		JudgeFees:        collections.NewItem(sb, types.JudgeFeesKey, "judge_fees", collections.Uint64Value),
		JudgePaidTotal:   collections.NewItem(sb, types.JudgePaidTotalKey, "judge_paid_total", collections.Uint64Value),
		UnwoundPaidTotal: collections.NewItem(sb, types.UnwoundPaidTotalKey, "unwound_paid_total", collections.Uint64Value),
	}

	schema, err := sb.Build()
	if err != nil {
		panic(err)
	}
	k.Schema = schema

	return k
}

// GetAuthority returns the module's authority.
func (k Keeper) GetAuthority() []byte {
	return k.authority
}
