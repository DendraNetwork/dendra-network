package keeper_test

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// A registration goes through the new record rules: a weights merkle root and a compute configuration.
func TestG8RegisterModelNeedsMerkleRootAndCompute(t *testing.T) {
	f, srv, auth := registryFixture(t)
	for i, tc := range []struct {
		name   string
		mutate func(*types.Model)
		want   string
	}{
		{"no merkle root", func(m *types.Model) { m.Artifacts[0].MerkleRoot = "" }, "merkle_root must be 64 lowercase hex digits"},
		{"no compute configuration", func(m *types.Model) { m.Compute = types.ComputeConfig{} }, "compute configuration required"},
		{"an engine outside engines", func(m *types.Model) { m.Compute.Engine = "stray-engine-0.6.0" }, "is not one of the model's engines"},
	} {
		m := model(fmt.Sprintf("m-%d", i), types.ModelKind_MODEL_KIND_TEXT, 200)
		tc.mutate(&m)
		_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: m})
		require.ErrorIs(t, err, types.ErrInvalidModel, tc.name)
		require.ErrorContains(t, err, tc.want, tc.name)
	}
}

// The export of a state the messages produce must load. `a` ends at 300; at 300 it can no longer be
// declared, so RegisterModel admits `b` with its weights (or its merkle root); the export carries both,
// `a` not revoked, and their activities [200, 300) and [500, end) do not overlap, so InitGenesis accepts it.
// Control: the same pair with an end that is not reached at b's activation (N5) stays refused.
func TestG8ExportOfAnEndedModelAndItsSuccessorLoads(t *testing.T) {
	for _, field := range []string{"weights", "merkle root"} {
		t.Run(field, func(t *testing.T) {
			f, srv, auth := registryFixture(t)
			register(t, f, srv, auth, 10, model("a", types.ModelKind_MODEL_KIND_TEXT, 200))
			_, err := srv.DeregisterModel(at(f, 250), &types.MsgDeregisterModel{Authority: auth, Id: "a", SunsetHeight: 300})
			require.NoError(t, err)
			b := model("b", types.ModelKind_MODEL_KIND_TEXT, 500)
			if field == "weights" {
				b.Artifacts[0].Sha256 = sha("a")
			} else {
				b.Artifacts[0].MerkleRoot = sha("merkle:a")
			}
			_, err = srv.RegisterModel(at(f, 299), &types.MsgRegisterModel{Authority: auth, Model: b})
			require.ErrorIs(t, err, types.ErrSameWeights, "control: before the end, the %s are taken", field)
			register(t, f, srv, auth, 300, b)

			exported, err := f.keeper.ExportGenesis(at(f, 400))
			require.NoError(t, err)
			require.NoError(t, exported.Validate(), "the export of a state the messages produced validates")
			g := initFixture(t)
			require.NoError(t, g.keeper.InitGenesis(at(g, 401), *exported), "and loads")

			// N5: the same pair with a's end after b's activation overlaps, and is refused.
			overlapping := *exported
			overlapping.Models = append([]types.Model(nil), exported.Models...)
			for i := range overlapping.Models {
				if overlapping.Models[i].Id == "a" {
					overlapping.Models[i].SunsetHeight = 501
				}
			}
			require.ErrorContains(t, overlapping.Validate(), "carry the same "+field)
			h := initFixture(t)
			require.Error(t, h.keeper.InitGenesis(at(h, 401), overlapping))
		})
	}
}

// R1 of the consensus review, at the keeper: an import at height 601 of x (revoked at 1000, a height the
// messages never write above the current one) and y on the same weights would leave both active between
// 601 and 1000. InitGenesis refuses it.
func TestG8ImportWithAFutureRevocationIsRefused(t *testing.T) {
	x := model("x", types.ModelKind_MODEL_KIND_TEXT, 1)
	y := model("y", types.ModelKind_MODEL_KIND_TEXT, 1)
	y.Artifacts[0].Sha256, y.Artifacts[0].MerkleRoot = x.Artifacts[0].Sha256, x.Artifacts[0].MerkleRoot
	x.RevokedHeight, x.RegisteredHeight, y.RegisteredHeight = 1000, 1, 1
	gs := types.GenesisState{Params: types.NewParams(testAnnounce, testTransition), Models: []types.Model{x, y}}
	g := initFixture(t)
	require.ErrorContains(t, g.keeper.InitGenesis(at(g, 601), gs), "overlapping activity")
	_, ok := g.keeper.GetModel(g.ctx, "y")
	require.False(t, ok, "nothing is stored by a refused import")
}

// Random message sequences on models that share three weights digests and three merkle roots, recopied
// from the consensus review: after each step the export validates and loads, and no two records on one
// digest or one root are active at a common height. The rule of the first pass (any two records not revoked
// refused) is counted too, to show the generator reaches the re-registration after an end.
func TestG8RandomRegistrySequencesExportAndLoad(t *testing.T) {
	strictHits := 0
	for seed := int64(0); seed < 400; seed++ {
		r := rand.New(rand.NewSource(seed))
		f, srv, auth := registryFixture(t)
		h := int64(10)
		ids := []string{}
		for step := 0; step < 40; step++ {
			h += 1 + r.Int63n(150)
			ctx := at(f, h)
			switch op := r.Intn(4); {
			case op == 0 || len(ids) == 0:
				id := fmt.Sprintf("m%d", len(ids))
				m := model(id, types.ModelKind_MODEL_KIND_TEXT, h+testAnnounce+r.Int63n(300))
				m.Artifacts[0].Sha256 = sha(fmt.Sprintf("w%d", r.Intn(3)))
				m.Artifacts[0].MerkleRoot = sha(fmt.Sprintf("merkle:w%d", r.Intn(3)))
				if _, err := srv.RegisterModel(ctx, &types.MsgRegisterModel{Authority: auth, Model: m}); err == nil {
					ids = append(ids, id)
				}
			case op == 1:
				id := ids[r.Intn(len(ids))]
				m, _ := f.keeper.GetModel(f.ctx, id)
				from := h
				if m.ActivateHeight > from {
					from = m.ActivateHeight
				}
				_, _ = srv.DeregisterModel(ctx, &types.MsgDeregisterModel{Authority: auth, Id: id, SunsetHeight: from + testTransition + r.Int63n(200)})
			case op == 2:
				_, _ = srv.CancelSunset(ctx, &types.MsgCancelSunset{Authority: auth, Id: ids[r.Intn(len(ids))]})
			default:
				if r.Intn(3) == 0 {
					_, _ = srv.RevokeModel(ctx, &types.MsgRevokeModel{Authority: auth, Id: ids[r.Intn(len(ids))], Reason: "x"})
				}
			}
			exported, err := f.keeper.ExportGenesis(ctx)
			require.NoError(t, err)
			require.NoError(t, exported.Validate(), "seed %d step %d height %d", seed, step, h)
			g := initFixture(t)
			require.NoError(t, g.keeper.InitGenesis(at(g, h+1), *exported), "seed %d step %d", seed, step)

			for i, a := range exported.Models {
				for _, b := range exported.Models[i+1:] {
					if a.Artifacts[0].Sha256 != b.Artifacts[0].Sha256 && a.Artifacts[0].MerkleRoot != b.Artifacts[0].MerkleRoot {
						continue
					}
					if a.RevokedHeight == 0 && b.RevokedHeight == 0 {
						strictHits++
					}
					lo := a.ActivateHeight
					if b.ActivateHeight > lo {
						lo = b.ActivateHeight
					}
					// If two activities meet, they meet at the later activation.
					require.False(t, a.ActiveAt(lo) && b.ActiveAt(lo), "seed %d: %s and %s both active at %d", seed, a.Id, b.Id, lo)
				}
			}
		}
	}
	t.Logf("pairs of records not revoked on the same weights or root in exported states: %d", strictHits)
	require.Positive(t, strictHits, "the generator reaches the re-registration after an end")
}

// A merkle root is unique like the weights digest, over the same set: the records still declarable at the
// height of the vote. A dated end that is not reached keeps the root taken; once reached, or after a
// revocation, the root is free.
func TestG8RegisterModelRefusesSameMerkleRoot(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("a", types.ModelKind_MODEL_KIND_TEXT, 200))
	copyOfA := model("b", types.ModelKind_MODEL_KIND_TEXT, 500)
	copyOfA.Artifacts[0].MerkleRoot = sha("merkle:a")
	_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: copyOfA})
	require.ErrorIs(t, err, types.ErrSameWeights)
	require.ErrorContains(t, err, "merkle root")

	_, err = srv.DeregisterModel(at(f, 250), &types.MsgDeregisterModel{Authority: auth, Id: "a", SunsetHeight: 250 + testTransition})
	require.NoError(t, err)
	_, err = srv.RegisterModel(at(f, 260), &types.MsgRegisterModel{Authority: auth, Model: copyOfA})
	require.ErrorIs(t, err, types.ErrSameWeights, "a dated end not reached keeps the root taken")
	require.ErrorContains(t, err, "merkle root")
	register(t, f, srv, auth, 250+testTransition, copyOfA) // the end is reached: the root is free again

	other := model("c", types.ModelKind_MODEL_KIND_TEXT, 200)
	register(t, f, srv, auth, 10, other)
	_, err = srv.RevokeModel(at(f, 20), &types.MsgRevokeModel{Authority: auth, Id: "c", Reason: "broken quantisation"})
	require.NoError(t, err)
	copyOfC := model("d", types.ModelKind_MODEL_KIND_TEXT, 200)
	copyOfC.Artifacts[0].MerkleRoot = sha("merkle:c")
	register(t, f, srv, auth, 20, copyOfC)
}
