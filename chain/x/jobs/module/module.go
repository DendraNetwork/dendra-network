package jobs

import (
	"context"
	"encoding/json"
	"fmt"

	"cosmossdk.io/core/appmodule"
	"github.com/cosmos/cosmos-sdk/client"
	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"
	sdk "github.com/cosmos/cosmos-sdk/types"
	"github.com/cosmos/cosmos-sdk/types/module"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"
	"google.golang.org/grpc"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

var (
	_ module.AppModuleBasic = (*AppModule)(nil)
	_ module.AppModule      = (*AppModule)(nil)
	_ module.HasGenesis     = (*AppModule)(nil)

	_ appmodule.AppModule       = (*AppModule)(nil)
	_ appmodule.HasBeginBlocker = (*AppModule)(nil)
	_ appmodule.HasEndBlocker   = (*AppModule)(nil)
)

// AppModule implements the AppModule interface that defines the inter-dependent methods that modules need to implement
type AppModule struct {
	cdc        codec.Codec
	keeper     keeper.Keeper
	authKeeper types.AuthKeeper
	bankKeeper types.BankKeeper
}

func NewAppModule(
	cdc codec.Codec,
	keeper keeper.Keeper,
	authKeeper types.AuthKeeper,
	bankKeeper types.BankKeeper,
) AppModule {
	return AppModule{
		cdc:        cdc,
		keeper:     keeper,
		authKeeper: authKeeper,
		bankKeeper: bankKeeper,
	}
}

// IsAppModule implements the appmodule.AppModule interface.
func (AppModule) IsAppModule() {}

// Name returns the name of the module as a string.
func (AppModule) Name() string {
	return types.ModuleName
}

// RegisterLegacyAminoCodec registers the amino codec
func (AppModule) RegisterLegacyAminoCodec(*codec.LegacyAmino) {}

// RegisterGRPCGatewayRoutes registers the gRPC Gateway routes for the module.
func (AppModule) RegisterGRPCGatewayRoutes(clientCtx client.Context, mux *runtime.ServeMux) {
	if err := types.RegisterQueryHandlerClient(clientCtx.CmdContext, mux, types.NewQueryClient(clientCtx)); err != nil {
		panic(err)
	}
}

// RegisterInterfaces registers a module's interface types and their concrete implementations as proto.Message.
func (AppModule) RegisterInterfaces(registrar codectypes.InterfaceRegistry) {
	types.RegisterInterfaces(registrar)
}

// RegisterServices registers a gRPC query service to respond to the module-specific gRPC queries
func (am AppModule) RegisterServices(registrar grpc.ServiceRegistrar) error {
	types.RegisterMsgServer(registrar, keeper.NewMsgServerImpl(am.keeper))
	types.RegisterQueryServer(registrar, keeper.NewQueryServerImpl(am.keeper))

	// The runtime hands this module its `module.Configurator`, which is also the service registrar,
	// and migrations are registered through it. `RunMigrations` refuses a module whose
	// ConsensusVersion moved without a handler for each step, so a bump of the version below without
	// the matching line here halts the chain at the upgrade height. Versions 3 to 5 have no step from
	// 2 and this binary registers no plan (app/upgrades.go), so the step below is never run by it.
	if cfg, ok := registrar.(module.Configurator); ok {
		if err := cfg.RegisterMigration(types.ModuleName, 1, keeper.NewMigrator(am.keeper).Migrate1to2); err != nil {
			return err
		}
	}
	return nil
}

// DefaultGenesis returns a default GenesisState for the module, marshalled to json.RawMessage.
// The default GenesisState is defined by the module and is mainly used for testing.
func (am AppModule) DefaultGenesis(codec.JSONCodec) json.RawMessage {
	return am.cdc.MustMarshalJSON(types.DefaultGenesis())
}

// ValidateGenesis validates the GenesisState, given in its json.RawMessage form.
func (am AppModule) ValidateGenesis(_ codec.JSONCodec, _ client.TxEncodingConfig, bz json.RawMessage) error {
	var genState types.GenesisState
	if err := am.cdc.UnmarshalJSON(bz, &genState); err != nil {
		return fmt.Errorf("failed to unmarshal %s genesis state: %w", types.ModuleName, err)
	}

	return genState.Validate()
}

// InitGenesis performs the module's genesis initialization. It returns no validator updates.
func (am AppModule) InitGenesis(ctx sdk.Context, _ codec.JSONCodec, gs json.RawMessage) {
	var genState types.GenesisState
	// Initialize global index to index in genesis state
	if err := am.cdc.UnmarshalJSON(gs, &genState); err != nil {
		panic(fmt.Errorf("failed to unmarshal %s genesis state: %w", types.ModuleName, err))
	}

	if err := am.keeper.InitGenesis(ctx, genState); err != nil {
		panic(fmt.Errorf("failed to initialize %s genesis state: %w", types.ModuleName, err))
	}
}

// ExportGenesis returns the module's exported genesis state as raw JSON bytes.
func (am AppModule) ExportGenesis(ctx sdk.Context, _ codec.JSONCodec) json.RawMessage {
	genState, err := am.keeper.ExportGenesis(ctx)
	if err != nil {
		panic(fmt.Errorf("failed to export %s genesis state: %w", types.ModuleName, err))
	}

	bz, err := am.cdc.MarshalJSON(genState)
	if err != nil {
		panic(fmt.Errorf("failed to marshal %s genesis state: %w", types.ModuleName, err))
	}

	return bz
}

// ConsensusVersion is a sequence number for state-breaking change of the module.
// It should be incremented on each consensus-breaking change introduced by the module.
// To avoid wrong/empty versions, the initial version should be set to 1.
//
// 2 was consensus epoch 15: the version moved so that `RunMigrations` ran
// `keeper.Migrator.Migrate1to2`, which writes the five new parameters at 0 and nothing else. Epochs
// before it reached the network by a fresh genesis, which is why the number never moved until then.
//
// 3 is consensus epoch 16, which a chain reaches only from a new genesis (app/upgrades.go registers no
// plan). No migration leads from 2 to 3: the number moves so that the consensus epoch guard
// (app/epoch_guard.go) refuses a state of epoch 15, which holds x/jobs at 2.
//
// 4 is consensus epoch 16 with the live-job index (G99, keeper/job_live.go): the store of x/jobs holds a
// second collection, written by every write of a job, which the walks of the end blocker, the exit guard
// and every work draw read in place of every job. A state written at 3 holds jobs and no index, so those
// walks would see none of the jobs in flight. No migration leads from 3 to 4: the number moves so that the
// consensus epoch guard refuses such a state, as it refuses epoch 15; a chain at 4 starts from a new
// genesis, whose InitGenesis rebuilds the index and checks it.
//
// 5 is consensus epoch 16 with the answer hash (F15, types/commit_answer_hash.go::ValidateCommitAnswerHash):
// MsgCreateCommit and Commit carry answer_hash (field 90), which a primary commit must carry, at CreateCommit
// and at the genesis import. Acceptance moves both ways: this binary refuses a primary commit without the
// hash, and a binary at 4 refuses any message that carries field 90, as an unknown critical field. A state
// written at 4 holds primary commits without the hash, and its network accepts commits this binary refuses,
// so the first divergence would be a results hash that names no cause. No migration leads from 4 to 5: the
// number moves so that the consensus epoch guard refuses such a state at its first block, and so that a kit
// reading the version (cmd/dendra-miner/internal/presence/commit_kit.go::CommitAnswerJobsVersion) sends
// the field to a chain at 5 only; a chain at 5 starts from a new genesis.
func (AppModule) ConsensusVersion() uint64 { return 5 }

// BeginBlock contains the logic that is automatically triggered at the beginning of each block.
// The begin block implementation is optional.
func (am AppModule) BeginBlock(_ context.Context) error {
	return nil
}

// EndBlock contains the logic that is automatically triggered at the end of each block.
// This is where deferred committee reveal (anti-grinding) happens -- see keeper.EndBlock.
func (am AppModule) EndBlock(ctx context.Context) error {
	return am.keeper.EndBlock(ctx)
}
