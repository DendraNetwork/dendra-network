package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// G8, follow-up s13: an enforced registry requires sealed verdicts (types/params_registry_sealed_test.go,
// TestG8S13_AnEnforcedRegistryRequiresSealedVerdicts). This bench holds the two paths that install parameters
// to that rule, the vote (msg_update_params.go::UpdateParams) and the genesis import (genesis.go::InitGenesis,
// which InitChain calls without GenesisState.Validate). The migration of x/jobs (migrations.go::Migrate1to2)
// writes neither field, and no upgrade plan of this binary runs it (app/upgrades.go::upgradePlans is empty).

const s13Refusal = "enforce_model_registry requires sealed_verdicts"

func s13Sealed(p types.Params, on bool) types.Params {
	p.SealedVerdicts = on
	if on {
		p.VerdictCommitBlocks, p.VerdictRevealBlocks, p.AuditMaxRounds = 120, 60, 1
	}
	return p
}

// s13Vote stores `from`, votes `to` and returns the stored parameters with the vote's error.
func s13Vote(t *testing.T, from, to types.Params) (types.Params, error) {
	t.Helper()
	f := initFixture(t)
	require.NoError(t, f.keeper.Params.Set(f.ctx, from))
	authority, err := f.addressCodec.BytesToString(f.keeper.GetAuthority())
	require.NoError(t, err)
	_, err = keeper.NewMsgServerImpl(f.keeper).UpdateParams(f.ctx, &types.MsgUpdateParams{Authority: authority, Params: to})
	stored, gErr := f.keeper.Params.Get(f.ctx)
	require.NoError(t, gErr)
	return stored, err
}

// s13Genesis imports a genesis carrying `p` and reports whether parameters were installed.
func s13Genesis(t *testing.T, p types.Params) (bool, error) {
	t.Helper()
	f := initFixture(t)
	require.NoError(t, f.keeper.Params.Remove(f.ctx))
	err := f.keeper.InitGenesis(f.ctx, types.GenesisState{Params: p})
	has, hErr := f.keeper.Params.Has(f.ctx)
	require.NoError(t, hErr)
	return has, err
}

func TestG8S13_TheParamsWritePathsRefuseTheRegistryWithJuriesInTheOpen(t *testing.T) {
	off := keeper.OptimisticOverlay(keeper.RedundantTestParams())
	armedOpen := off
	armedOpen.EnforceModelRegistry = true
	armedSealed := s13Sealed(armedOpen, true)

	// A vote that arms the registry while juries vote in the open is refused, and installs nothing.
	stored, err := s13Vote(t, off, armedOpen)
	require.ErrorContains(t, err, s13Refusal)
	require.False(t, stored.EnforceModelRegistry, "the refused vote installed nothing")

	// A vote that turns sealed verdicts off under an armed registry is refused too.
	stored, err = s13Vote(t, armedSealed, s13Sealed(armedOpen, false))
	require.ErrorContains(t, err, s13Refusal)
	require.True(t, stored.SealedVerdicts, "the refused vote installed nothing")

	// The witness: one vote arms both, and it passes.
	stored, err = s13Vote(t, off, armedSealed)
	require.NoError(t, err)
	require.True(t, stored.EnforceModelRegistry)
	require.True(t, stored.SealedVerdicts)

	// A genesis carrying the pair is refused at load time and installs no parameters; with sealed juries it loads.
	has, err := s13Genesis(t, armedOpen)
	require.ErrorContains(t, err, s13Refusal)
	require.False(t, has, "the refused genesis installed no params")
	has, err = s13Genesis(t, armedSealed)
	require.NoError(t, err)
	require.True(t, has)
}
