package app

import (
	"encoding/json"
	"fmt"

	"github.com/cosmos/cosmos-sdk/codec"

	emissiontypes "github.com/DendraNetwork/dendra-network/chain/x/emission/types"
	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// CheckMainnetPresencePay refuses a mainnet state whose pay could reach a miner that serves no model. The mainnet
// pays GPU presence by the presence model, which requires work in the window
// (x/jobs/keeper/presence_source.go::workedSince), and a miner that declares no model is drawn for none. The other
// model, the reserve split, fills an AvailPool that x/jobs shares among the present miners
// (x/jobs/keeper/availability.go::payAvailability), with no reading of the models they serve. So the emission
// model must be the presence model, and `avail_require_demand` must be on, so that the AvailPool, if it ever
// held anything, pays only miners that served demand.
func CheckMainnetPresencePay(cdc codec.Codec, state map[string]json.RawMessage) error {
	var em emissiontypes.GenesisState
	if err := cdc.UnmarshalJSON(state[emissiontypes.ModuleName], &em); err != nil {
		return fmt.Errorf("app_state.%s: %w", emissiontypes.ModuleName, err)
	}
	if em.Params.Model != emissiontypes.EmissionModel_EMISSION_MODEL_PRESENCE {
		return fmt.Errorf("emission.params.model is %s: the mainnet pays by the presence model, where presence needs work in the window", em.Params.Model)
	}
	var jobs jobstypes.GenesisState
	if err := cdc.UnmarshalJSON(state[jobstypes.ModuleName], &jobs); err != nil {
		return fmt.Errorf("app_state.%s: %w", jobstypes.ModuleName, err)
	}
	if !jobs.Params.AvailRequireDemand {
		return fmt.Errorf("jobs.params.avail_require_demand is false: the AvailPool would pay a present miner that serves no demand")
	}
	return nil
}
