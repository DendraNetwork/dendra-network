package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The bound is the total supply decided by R129, 10 000 000 DNDR, written here in DNDR from the decision and not
// from the constant: 1 DNDR is 1 000 000 udndr.
func TestMaxPriceIsTheTotalSupply(t *testing.T) {
	require.Equal(t, uint64(10_000_000)*1_000_000, types.MaxPriceUdndr)
}

// Each of the three prices of a work model is at most the total supply (types.MaxPriceUdndr), the bound included:
// each refusal is one price out of its bound, the two others valid, and names that price. The input price cannot
// pass the bound alone, since it is at most the output price: one above the bound over an output price at the bound
// is refused for its own bound first. A judge or an embedder still carries no price.
func TestValidatePricesCapsEachPriceAtTheTotalSupply(t *testing.T) {
	text, image := types.ModelKind_MODEL_KIND_TEXT, types.ModelKind_MODEL_KIND_IMAGE
	const top = ^uint64(0)
	const bound = types.MaxPriceUdndr
	const fee = "min_job_fee_udndr must not exceed the total supply of 10000000000000 udndr"
	const out = "price_out_per_mtok_udndr must not exceed the total supply of 10000000000000 udndr"
	const in = "price_in_per_mtok_udndr must not exceed the total supply of 10000000000000 udndr"
	for _, tc := range []struct {
		name    string
		kind    types.ModelKind
		f, o, i uint64
		want    string // empty: accepted
	}{
		{"the three at the bound", text, bound, bound, bound, ""},
		{"the three at the bound on an image model", image, bound, bound, bound, ""},
		{"a fee at the bound", text, bound, 2_000, 500, ""},
		{"an output price at the bound", text, 1_000, bound, 500, ""},
		{"an input price at the bound", text, 1_000, bound, bound, ""},
		{"a fee one above the bound", text, bound + 1, 2_000, 500, fee + ": got 10000000000001"},
		{"an output price one above the bound", text, 1_000, bound + 1, 500, out + ": got 10000000000001"},
		{"an input price one above the bound", text, 1_000, bound, bound + 1, in + ": got 10000000000001"},
		{"a fee one above the bound on an image model", image, bound + 1, 2_000, 500, fee},
		{"an output price one above the bound on an image model", image, 1_000, bound + 1, 500, out},
		{"an input price one above the bound on an image model", image, 1_000, bound, bound + 1, in},
		{"the largest fee", text, top, 2_000, 500, fee + ": got 18446744073709551615"},
		{"the largest output price", text, 1_000, top, 500, out + ": got 18446744073709551615"},
		{"the largest input price", text, 1_000, 2_000, top, in + ": got 18446744073709551615"},
		{"the largest prices", text, top, top, top, fee},
		{"the largest prices on an image model", image, top, top, top, fee},
		{"the largest input price over the largest output price", text, 1_000, top, top, out},
	} {
		err := types.ValidatePrices(tc.kind, tc.f, tc.o, tc.i)
		if tc.want == "" {
			require.NoError(t, err, tc.name)
		} else {
			require.ErrorContains(t, err, tc.want, tc.name)
		}
	}
}

// Model.ValidateBasic applies the bound, so both write paths do: RegisterModel and the genesis validation.
func TestModelValidateBasicReadsTheBound(t *testing.T) {
	m := validModel()
	m.MinJobFeeUdndr, m.PriceOutPerMtokUdndr, m.PriceInPerMtokUdndr = types.MaxPriceUdndr, types.MaxPriceUdndr, types.MaxPriceUdndr
	require.NoError(t, m.ValidateBasic(), "the three at the bound")
	for name, set := range map[string]func(*types.Model){
		"min_job_fee_udndr":        func(m *types.Model) { m.MinJobFeeUdndr++ },
		"price_out_per_mtok_udndr": func(m *types.Model) { m.PriceOutPerMtokUdndr++ },
		"price_in_per_mtok_udndr":  func(m *types.Model) { m.PriceInPerMtokUdndr++ },
	} {
		over := m
		set(&over)
		want := name + " must not exceed the total supply"
		require.ErrorContains(t, over.ValidateBasic(), want, name)
		require.ErrorContains(t, types.GenesisState{Params: types.DefaultParams(), Models: []types.Model{over}}.Validate(), want, name)
	}
}
