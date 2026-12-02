package keeper_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// Adversarial review of S8 (the model registry wave, at eb63863).

// R6. `activate_height` has no upper bound in `RegisterModel`; `DeregisterModel` then computes
// `max(h, activate) + min_transition_blocks`, which wraps for an activation near the int64 limit, and
// accepts a sunset below the activation. The stored record breaks `Model.ValidateBasic`, so the next
// export is refused by `InitGenesis`.
func TestRelectureS8DeregisterNeverWritesAnInvalidRecord(t *testing.T) {
	f, srv, gov := registryFixture(t)
	// The fix asked: the activation is bounded at registration (h + MaxDelayBlocks)...
	far := model("far", types.ModelKind_MODEL_KIND_TEXT, math.MaxInt64-10)
	_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: gov, Model: far})
	require.ErrorContains(t, err, "MaxDelayBlocks", "an activation beyond the delay bound is refused at registration")
	// ...and a genesis may still carry such a record, so the retirement's sum must not wrap.
	require.NoError(t, f.keeper.InitGenesis(at(f, 10), types.GenesisState{
		Params: types.NewParams(testAnnounce, testTransition), Models: []types.Model{far}}))
	_, err = srv.DeregisterModel(at(f, 20), &types.MsgDeregisterModel{Authority: gov, Id: "far", SunsetHeight: 30})
	if err == nil {
		got, gErr := f.keeper.Models.Get(f.ctx, "far")
		require.NoError(t, gErr)
		require.NoError(t, got.ValidateBasic(), "DeregisterModel accepted a sunset that breaks the record rules")
	}
	exported, err := f.keeper.ExportGenesis(at(f, 30))
	require.NoError(t, err)
	g := initFixture(t)
	require.NoError(t, g.keeper.InitGenesis(at(g, 31), *exported), "the export of a state the messages produced must load")
}

// R7. Every height of the registry is absolute and travels as is (`genesis.go`), while x/jobs re-dates
// its own heights at an import and supports `--for-zero-height` (`pool_freeze.go::frozenPoolAnchor`).
// After a zero-height import a judge revoked at 500 is the judge in force again at every height below 500.
func TestRelectureS8ZeroHeightImportNeverRevivesARevokedJudge(t *testing.T) {
	f, srv, gov := registryFixture(t)
	judge := types.ModelKind_MODEL_KIND_JUDGE
	register(t, f, srv, gov, 1, model("j1", judge, 200))
	_, err := srv.RevokeModel(at(f, 500), &types.MsgRevokeModel{Authority: gov, Id: "j1", Reason: "bad weights"})
	require.NoError(t, err)
	register(t, f, srv, gov, 500, model("j2", judge, 700))
	cur, ok := f.keeper.CurrentOfKind(at(f, 1000), judge, 1000)
	require.True(t, ok)
	require.Equal(t, "j2", cur.Id, "control: j2 in force on the source chain")

	exported, err := f.keeper.ExportGenesis(at(f, 1000))
	require.NoError(t, err)
	g := initFixture(t)
	// The fix asked: the zero-height import is refused, an export at a height is asked for. Either that, or
	// the revoked judge stays out of force.
	if err := g.keeper.InitGenesis(at(g, 0), *exported); err != nil { // zero-height import: the chain restarts at 1
		require.ErrorContains(t, err, "zero-height export")
		return
	}
	cur, ok = g.keeper.CurrentOfKind(at(g, 300), judge, 300)
	require.False(t, ok && cur.Id == "j1", "a revoked judge is in force again after a zero-height import")
}
