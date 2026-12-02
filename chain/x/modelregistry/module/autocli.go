package modelregistry

import (
	autocliv1 "cosmossdk.io/api/cosmos/autocli/v1"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// AutoCLIOptions implements the autocli.HasAutoCLIConfig interface.
func (am AppModule) AutoCLIOptions() *autocliv1.ModuleOptions {
	return &autocliv1.ModuleOptions{
		Query: &autocliv1.ServiceCommandDescriptor{
			Service: types.Query_serviceDesc.ServiceName,
			RpcCommandOptions: []*autocliv1.RpcCommandOptions{
				{
					RpcMethod: "Params",
					Use:       "params",
					Short:     "Shows the parameters of the module",
				},
				{
					RpcMethod:      "Model",
					Use:            "model [id]",
					Short:          "Shows a registered model",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "id"}},
				},
				{
					RpcMethod: "Models",
					Use:       "models",
					Short:     "Lists every registered model",
				},
				{
					RpcMethod:      "CurrentModels",
					Use:            "current-models [height]",
					Short:          "Lists the work models active at a height and the judge and embedder in force (0: current height)",
					PositionalArgs: []*autocliv1.PositionalArgDescriptor{{ProtoField: "height", Optional: true}},
				},
			},
		},
		Tx: &autocliv1.ServiceCommandDescriptor{
			Service:              types.Msg_serviceDesc.ServiceName,
			EnhanceCustomCommand: true, // only required if you want to use the custom command
			RpcCommandOptions: []*autocliv1.RpcCommandOptions{
				{
					RpcMethod: "UpdateParams",
					Skip:      true, // skipped because authority gated
				},
				// The five model messages are signed by x/gov: they travel inside a proposal, never as a
				// transaction of their own.
				{RpcMethod: "RegisterModel", Skip: true},
				{RpcMethod: "DeregisterModel", Skip: true},
				{RpcMethod: "CancelSunset", Skip: true},
				{RpcMethod: "RevokeModel", Skip: true},
				{RpcMethod: "SetModelPrice", Skip: true},
			},
		},
	}
}
