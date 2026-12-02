package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

func genesisWithParams(p types.Params) types.GenesisState {
	gs := types.DefaultGenesis()
	gs.Params = p
	return *gs
}

// (4) Every init path validates its params, not only `validate-genesis`. A hand-built genesis reaches
// `InitGenesis` directly, and the cross bounds of optimistic mode must hold there too.
func TestInitGenesisRefusesInvalidParams(t *testing.T) {
	f := initFixture(t)

	p := keeper.RedundantTestParams()
	p.VerificationMode = 1 // armed without any of the bounds the mode requires
	err := f.keeper.InitGenesis(f.ctx, genesisWithParams(p))
	require.Error(t, err,
		"params rejected by `Params.Validate()` were set anyway: the guard then only holds for the "+
			"paths that call `validate-genesis`")
}
