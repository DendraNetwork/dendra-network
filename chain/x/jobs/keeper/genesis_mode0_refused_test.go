package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// A genesis in the redundant mode is refused at load time, whatever tool built it: the refusal is
// `genesis.go::InitGenesis` validating the parameters, and nothing is written.
func TestInitGenesisRefusesTheRedundantMode(t *testing.T) {
	f := initFixture(t)
	gs := types.DefaultGenesis()
	require.NoError(t, f.keeper.InitGenesis(f.ctx, *gs), "the default genesis loads")

	g := initFixture(t)
	before, err := g.keeper.Params.Get(g.ctx)
	require.NoError(t, err)
	gs = types.DefaultGenesis()
	gs.Params.VerificationMode = 0
	err = g.keeper.InitGenesis(g.ctx, *gs)
	require.ErrorContains(t, err, "refused at load time")
	require.ErrorContains(t, err, "verification_mode=0 is refused")
	after, err := g.keeper.Params.Get(g.ctx)
	require.NoError(t, err)
	require.Equal(t, before, after, "a refused genesis writes no parameters")
}
