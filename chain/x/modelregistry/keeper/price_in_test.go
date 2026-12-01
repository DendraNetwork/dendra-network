package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// RegisterModel admits a work model only with an input price above zero and at most its output price, and a judge
// or an embedder only without one; the record keeps the price it was registered with.
func TestRegisterModelInputPrice(t *testing.T) {
	f, srv, auth := registryFixture(t)
	refused := func(name string, m types.Model, want string) {
		t.Helper()
		_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: m})
		require.ErrorIs(t, err, types.ErrInvalidModel, name)
		require.ErrorContains(t, err, want, name)
		_, stored := f.keeper.GetModel(f.ctx, m.Id)
		require.False(t, stored, "%s: nothing is stored", name)
	}

	noIn := model("no-in", types.ModelKind_MODEL_KIND_TEXT, 200)
	noIn.PriceInPerMtokUdndr = 0
	refused("a text model without input price", noIn, "price_in_per_mtok_udndr > 0")
	imageNoIn := model("image-no-in", types.ModelKind_MODEL_KIND_IMAGE, 200)
	imageNoIn.PriceInPerMtokUdndr = 0
	refused("an image model without input price", imageNoIn, "price_in_per_mtok_udndr > 0")
	above := model("above", types.ModelKind_MODEL_KIND_TEXT, 200)
	above.PriceInPerMtokUdndr = above.PriceOutPerMtokUdndr + 1
	refused("an input price above the output price", above, "must not exceed price_out_per_mtok_udndr")
	judge := model("judge-in", types.ModelKind_MODEL_KIND_JUDGE, 200)
	judge.PriceInPerMtokUdndr = 1
	refused("a judge with an input price", judge, "carries no price")
	embed := model("embed-in", types.ModelKind_MODEL_KIND_EMBEDDING, 200)
	embed.PriceInPerMtokUdndr = 1
	refused("an embedder with an input price", embed, "carries no price")

	flat := model("flat", types.ModelKind_MODEL_KIND_TEXT, 200)
	flat.PriceInPerMtokUdndr = flat.PriceOutPerMtokUdndr
	register(t, f, srv, auth, 10, flat)
	got, ok := f.keeper.GetModel(f.ctx, "flat")
	require.True(t, ok)
	require.Equal(t, flat.PriceOutPerMtokUdndr, got.PriceInPerMtokUdndr, "the input price is stored as registered")
}

// SetModelPrice writes the three prices together, or none: an input price at zero or above the output price is
// refused and leaves the record as it was, and a judge takes no input price either.
func TestSetModelPriceInputPrice(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("text", types.ModelKind_MODEL_KIND_TEXT, 200))
	register(t, f, srv, auth, 10, model("judge", types.ModelKind_MODEL_KIND_JUDGE, 200))
	before, _ := f.keeper.GetModel(f.ctx, "text")
	require.Equal(t, uint64(500), before.PriceInPerMtokUdndr, "premise: the fixture's input price")

	for name, tc := range map[string]struct {
		in   uint64
		want string
	}{
		"an input price at zero":                {0, "price_in_per_mtok_udndr > 0"},
		"an input price above the output price": {7001, "must not exceed price_out_per_mtok_udndr"},
		"an input price far above the output":   {types.MaxPriceUdndr, "must not exceed price_out_per_mtok_udndr"},
	} {
		_, err := srv.SetModelPrice(at(f, 20), &types.MsgSetModelPrice{Authority: auth, Id: "text",
			MinJobFeeUdndr: 5000, PriceOutPerMtokUdndr: 7000, PriceInPerMtokUdndr: tc.in})
		require.ErrorContains(t, err, tc.want, name)
		got, _ := f.keeper.GetModel(f.ctx, "text")
		require.Equal(t, before, got, "%s: the record is unchanged", name)
	}

	_, err := srv.SetModelPrice(at(f, 20), &types.MsgSetModelPrice{Authority: auth, Id: "judge", PriceInPerMtokUdndr: 1})
	require.ErrorIs(t, err, types.ErrModelState, "a judge takes no input price")

	_, err = srv.SetModelPrice(at(f, 20), &types.MsgSetModelPrice{Authority: auth, Id: "text",
		MinJobFeeUdndr: 5000, PriceOutPerMtokUdndr: 7000, PriceInPerMtokUdndr: 7000})
	require.NoError(t, err, "an input price equal to the output price")
	got, _ := f.keeper.GetModel(f.ctx, "text")
	require.Equal(t, uint64(7000), got.PriceInPerMtokUdndr)
	require.Equal(t, uint64(7000), got.PriceOutPerMtokUdndr)
	require.Equal(t, uint64(5000), got.MinJobFeeUdndr)
}
