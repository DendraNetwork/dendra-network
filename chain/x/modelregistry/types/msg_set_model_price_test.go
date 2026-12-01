package types_test

import (
	"strings"
	"testing"

	sdk "github.com/cosmos/cosmos-sdk/types"
	sdkerrors "github.com/cosmos/cosmos-sdk/types/errors"
	"github.com/stretchr/testify/require"

	"github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// Only a text or image model carries a price (keeper/msg_server_model.go::SetModelPrice refuses a judge or
// an embedder), so the stateless check of MsgSetModelPrice is ValidatePrices for a work kind: the three prices
// above zero and at most the total supply (types.MaxPriceUdndr), the input price at most the output price. Any
// other set, the three at zero and the three at 2^64-1 included, is refused before a vote (G8 review C1: a client
// that omits field 5 sends an input price of zero). The id is checked as every model id is (ValidateModelId); the
// authority is left to the handler and to the governance signer rule. The message is reached through
// sdk.HasValidateBasic, the interface x/gov and baseapp call.
func TestMsgSetModelPriceValidateBasic(t *testing.T) {
	const top = ^uint64(0)
	const bound = types.MaxPriceUdndr
	const needs = "a text or image model needs min_job_fee_udndr > 0, price_out_per_mtok_udndr > 0 and price_in_per_mtok_udndr > 0"
	const above = "price_in_per_mtok_udndr must not exceed price_out_per_mtok_udndr"
	const supply = " must not exceed the total supply of 10000000000000 udndr"
	auth := sdk.AccAddress(make([]byte, 20)).String()
	for _, tc := range []struct {
		name         string
		authority    string
		id           string
		fee, out, in uint64
		want         string // empty: accepted
	}{
		{"the decided prices of the smallest model", auth, "m", 1_000, 1_000_000, 250_000, ""},
		{"an input price equal to the output price", auth, "m", 1, 7, 7, ""},
		{"an input price of one udndr", auth, "m", 1, 7, 1, ""},
		{"the three at the total supply", auth, "m", bound, bound, bound, ""},
		{"the largest prices", auth, "m", top, top, top, "min_job_fee_udndr" + supply},
		{"a fee one above the total supply", auth, "m", bound + 1, 2_000, 500, "min_job_fee_udndr" + supply},
		{"an output price one above the total supply", auth, "m", 1_000, bound + 1, 500, "price_out_per_mtok_udndr" + supply},
		{"an input price one above the total supply", auth, "m", 1_000, bound, bound + 1, "price_in_per_mtok_udndr" + supply},
		{"the three at zero, which no priced model carries", auth, "m", 0, 0, 0, needs},
		{"an old client without input price", auth, "m", 1_000, 2_000_000, 0, needs},
		{"no fee", auth, "m", 0, 2_000, 500, needs},
		{"no output price", auth, "m", 1_000, 0, 500, needs},
		{"only a fee", auth, "m", 1_000, 0, 0, needs},
		{"only an output price", auth, "m", 0, 2_000, 0, needs},
		{"only an input price", auth, "m", 0, 0, 1, needs},
		{"an input price one above the output price", auth, "m", 1_000, 2_000, 2_001, above},
		{"the largest input price over a small output price", auth, "m", 1, 2, bound, above},
		{"an empty id", auth, "", 1_000, 2_000, 500, "model id must be 1 to 128 bytes, got 0"},
		{"an id one byte too long", auth, strings.Repeat("m", types.MaxModelIdLen+1), 1_000, 2_000, 500, "model id must be 1 to 128 bytes"},
		{"an id that starts with a dash", auth, "-m", 1_000, 2_000, 500, "must match"},
		{"an empty id on the three at zero", auth, "", 0, 0, 0, "model id must be 1 to 128 bytes, got 0"},
		{"an id at the length bound", auth, strings.Repeat("m", types.MaxModelIdLen), 1_000, 2_000, 500, ""},
		{"an empty authority is the handler's to refuse", "", "m", 1_000, 2_000, 500, ""},
		{"an authority that is not an address is the handler's to refuse", "governance", "m", 1_000, 2_000, 500, ""},
	} {
		var msg sdk.Msg = &types.MsgSetModelPrice{Authority: tc.authority, Id: tc.id,
			MinJobFeeUdndr: tc.fee, PriceOutPerMtokUdndr: tc.out, PriceInPerMtokUdndr: tc.in}
		checked, ok := msg.(sdk.HasValidateBasic)
		require.True(t, ok, "MsgSetModelPrice must implement sdk.HasValidateBasic, the check x/gov runs at deposit")
		err := checked.ValidateBasic()
		if tc.want == "" {
			require.NoError(t, err, tc.name)
			continue
		}
		require.ErrorIs(t, err, sdkerrors.ErrInvalidRequest, tc.name)
		require.ErrorContains(t, err, tc.want, tc.name)
	}
}

// Every set the message check admits is one that ValidatePrices admits for a work kind, and the reverse: the
// check is the module's price rule for the only kinds SetModelPrice prices, not a second rule beside it.
func TestMsgSetModelPriceValidateBasicIsValidatePricesForAWorkKind(t *testing.T) {
	values := []uint64{0, 1, 2, 3, 1_000, 250_000, 1_000_000, types.MaxPriceUdndr, types.MaxPriceUdndr + 1, ^uint64(0) - 1, ^uint64(0)}
	kinds := []types.ModelKind{types.ModelKind_MODEL_KIND_TEXT, types.ModelKind_MODEL_KIND_IMAGE}
	for _, fee := range values {
		for _, out := range values {
			for _, in := range values {
				some := false
				for _, k := range kinds {
					if types.ValidatePrices(k, fee, out, in) == nil {
						some = true
					}
				}
				var msg sdk.Msg = &types.MsgSetModelPrice{Id: "m", MinJobFeeUdndr: fee, PriceOutPerMtokUdndr: out, PriceInPerMtokUdndr: in}
				checked, ok := msg.(sdk.HasValidateBasic)
				require.True(t, ok, "MsgSetModelPrice must implement sdk.HasValidateBasic")
				err := checked.ValidateBasic()
				require.Equal(t, some, err == nil, "fee %d, out %d, in %d: %v", fee, out, in, err)
			}
		}
	}
}
