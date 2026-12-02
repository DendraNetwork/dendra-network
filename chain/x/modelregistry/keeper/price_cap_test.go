package keeper_test

import (
	"testing"

	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// RegisterModel admits a work model only with each of its three prices at most the total supply
// (types.MaxPriceUdndr, `types/model.go::ValidatePrices`): one price one above it is refused and nothing is stored,
// the three at it are stored as registered.
func TestRegisterModelRefusesAPriceAboveTheTotalSupply(t *testing.T) {
	f, srv, auth := registryFixture(t)
	const bound = types.MaxPriceUdndr
	for _, tc := range []struct {
		id      string
		f, o, i uint64
		want    string
	}{
		{"fee-over", bound + 1, 2_000, 500, "min_job_fee_udndr must not exceed the total supply"},
		{"out-over", 1_000, bound + 1, 500, "price_out_per_mtok_udndr must not exceed the total supply"},
		{"in-over", 1_000, bound, bound + 1, "price_in_per_mtok_udndr must not exceed the total supply"},
		{"all-top", ^uint64(0), ^uint64(0), ^uint64(0), "must not exceed the total supply"},
	} {
		m := model(tc.id, types.ModelKind_MODEL_KIND_TEXT, 200)
		m.MinJobFeeUdndr, m.PriceOutPerMtokUdndr, m.PriceInPerMtokUdndr = tc.f, tc.o, tc.i
		_, err := srv.RegisterModel(at(f, 10), &types.MsgRegisterModel{Authority: auth, Model: m})
		require.ErrorIs(t, err, types.ErrInvalidModel, tc.id)
		require.ErrorContains(t, err, tc.want, tc.id)
		_, stored := f.keeper.GetModel(f.ctx, tc.id)
		require.False(t, stored, "%s: nothing is stored", tc.id)
	}

	atBound := model("at-bound", types.ModelKind_MODEL_KIND_IMAGE, 200)
	atBound.MinJobFeeUdndr, atBound.PriceOutPerMtokUdndr, atBound.PriceInPerMtokUdndr = bound, bound, bound
	register(t, f, srv, auth, 10, atBound)
	got, ok := f.keeper.GetModel(f.ctx, "at-bound")
	require.True(t, ok)
	require.Equal(t, [3]uint64{bound, bound, bound}, [3]uint64{got.MinJobFeeUdndr, got.PriceOutPerMtokUdndr, got.PriceInPerMtokUdndr})
}

// SetModelPrice runs the same bound against the stored kind: a price one above the total supply is refused and the
// record is left as it was; the three at the bound are written.
func TestSetModelPriceRefusesAPriceAboveTheTotalSupply(t *testing.T) {
	f, srv, auth := registryFixture(t)
	register(t, f, srv, auth, 10, model("text", types.ModelKind_MODEL_KIND_TEXT, 200))
	before, _ := f.keeper.GetModel(f.ctx, "text")
	const bound = types.MaxPriceUdndr
	for name, p := range map[string][3]uint64{
		"min_job_fee_udndr":        {bound + 1, 2_000, 500},
		"price_out_per_mtok_udndr": {1_000, bound + 1, 500},
		"price_in_per_mtok_udndr":  {1_000, bound, bound + 1},
	} {
		_, err := srv.SetModelPrice(at(f, 20), &types.MsgSetModelPrice{Authority: auth, Id: "text",
			MinJobFeeUdndr: p[0], PriceOutPerMtokUdndr: p[1], PriceInPerMtokUdndr: p[2]})
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, name)
		require.ErrorContains(t, err, name+" must not exceed the total supply", name)
		got, _ := f.keeper.GetModel(f.ctx, "text")
		require.Equal(t, before, got, "%s: the record is unchanged", name)
	}

	_, err := srv.SetModelPrice(at(f, 20), &types.MsgSetModelPrice{Authority: auth, Id: "text",
		MinJobFeeUdndr: bound, PriceOutPerMtokUdndr: bound, PriceInPerMtokUdndr: bound})
	require.NoError(t, err, "the three at the bound")
	got, _ := f.keeper.GetModel(f.ctx, "text")
	require.Equal(t, [3]uint64{bound, bound, bound}, [3]uint64{got.MinJobFeeUdndr, got.PriceOutPerMtokUdndr, got.PriceInPerMtokUdndr})
}
