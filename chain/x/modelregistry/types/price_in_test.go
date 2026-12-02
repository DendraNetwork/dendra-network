package types_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// The input price per million tokens (R225, G63) follows the rule of the two other prices: above zero on a text or
// image model, and never above its output price; zero on a judge or an embedder, which no job pays. Each refusal
// is one price out of its bound, the two others valid, so that one rule cannot hide the absence of another. The
// bound of the total supply on each price is TestValidatePricesCapsEachPriceAtTheTotalSupply's.
func TestValidatePricesInputPrice(t *testing.T) {
	text, image := types.ModelKind_MODEL_KIND_TEXT, types.ModelKind_MODEL_KIND_IMAGE
	judge, embed := types.ModelKind_MODEL_KIND_JUDGE, types.ModelKind_MODEL_KIND_EMBEDDING
	const top = types.MaxPriceUdndr
	const needs = "a text or image model needs min_job_fee_udndr > 0, price_out_per_mtok_udndr > 0 and price_in_per_mtok_udndr > 0"
	const above = "price_in_per_mtok_udndr must not exceed price_out_per_mtok_udndr"
	const none = "a judge or embedding model carries no price"
	for _, tc := range []struct {
		name         string
		kind         types.ModelKind
		fee, out, in uint64
		want         string // empty: accepted
	}{
		{"the decided prices of the smallest model", text, 1_000, 1_000_000, 250_000, ""},
		{"an input price equal to the output price", text, 1, 7, 7, ""},
		{"an input price of one udndr", image, 1, 7, 1, ""},
		{"the largest prices", text, top, top, top, ""},
		{"a text model without input price", text, 1_000, 2_000, 0, needs},
		{"an image model without input price", image, 1_000, 2_000, 0, needs},
		{"a text model without fee", text, 0, 2_000, 500, needs},
		{"a text model without output price", text, 1_000, 0, 500, needs},
		{"an input price one above the output price", text, 1_000, 2_000, 2_001, above},
		{"an input price above the output price on an image model", image, 1_000, 2_000, top, above},
		{"a judge with only an input price", judge, 0, 0, 1, none},
		{"an embedder with only an input price", embed, 0, 0, 1, none},
		{"a judge with all three prices", judge, 1, 2, 1, none},
		{"a judge without price", judge, 0, 0, 0, ""},
		{"an embedder without price", embed, 0, 0, 0, ""},
	} {
		err := types.ValidatePrices(tc.kind, tc.fee, tc.out, tc.in)
		if tc.want == "" {
			require.NoError(t, err, tc.name)
		} else {
			require.ErrorContains(t, err, tc.want, tc.name)
		}
	}
}

// Model.ValidateBasic applies the rule, so both write paths do: RegisterModel and the genesis validation.
func TestModelValidateBasicReadsTheInputPrice(t *testing.T) {
	m := validModel()
	require.NoError(t, m.ValidateBasic(), "control")
	m.PriceInPerMtokUdndr = 0
	require.ErrorContains(t, m.ValidateBasic(), "price_in_per_mtok_udndr > 0")
	m.PriceInPerMtokUdndr = m.PriceOutPerMtokUdndr + 1
	require.ErrorContains(t, m.ValidateBasic(), "must not exceed price_out_per_mtok_udndr")
	require.ErrorContains(t, types.GenesisState{Params: types.DefaultParams(), Models: []types.Model{m}}.Validate(),
		"must not exceed price_out_per_mtok_udndr")
}
