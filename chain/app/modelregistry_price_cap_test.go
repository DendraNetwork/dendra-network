package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// TestModelPriceCapIsTheTableSupply holds the bound on a model's prices (x/modelregistry/types.MaxPriceUdndr,
// applied by types/model.go::ValidatePrices) to the total supply of the mainnet genesis table, the value of
// supply.total_udndr in dendra/onchain-staging/mainnet-genesis-table.json: a change of the supply in the table turns
// this test red until the bound moves with it. The table is DENDRA_MAINNET_TABLE when it is set, as for
// genesis_mainnet_decided_table_test.go::TestMainnetGenesisFromTheDecidedTable, and otherwise its place in the
// repository. The public tree has no dendra/onchain-staging, and there alone the test skips; a tree that holds the
// directory without the table, an entry without a value, or a value that is not a whole number of udndr is red.
func TestModelPriceCapIsTheTableSupply(t *testing.T) {
	path := os.Getenv("DENDRA_MAINNET_TABLE")
	if path == "" {
		staging := filepath.Join("..", "..", "dendra", "onchain-staging")
		if _, err := os.Stat(staging); errors.Is(err, fs.ErrNotExist) {
			t.Skipf("%s is not in this tree, which is then the public one: no mainnet table to read", staging)
		}
		path = filepath.Join(staging, "mainnet-genesis-table.json")
	}
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "the mainnet genesis table")
	var tab struct {
		Entries map[string]map[string]json.RawMessage `json:"entries"`
	}
	require.NoError(t, json.Unmarshal(raw, &tab), path)
	entry, ok := tab.Entries["supply.total_udndr"]
	require.True(t, ok, "%s has no entry supply.total_udndr", path)
	v, ok := entry["value"]
	require.True(t, ok, "supply.total_udndr holds no value")
	var s string
	require.NoError(t, json.Unmarshal(v, &s), "supply.total_udndr is written as a string of digits, as the binary writes an amount")
	supply, err := strconv.ParseUint(s, 10, 64)
	require.NoError(t, err, "supply.total_udndr %q", s)
	require.Equal(t, supply, modelregistrytypes.MaxPriceUdndr,
		"the total supply of the table moved: move types.MaxPriceUdndr with it, the bound of every model price")
}

// The mainnet genesis builder refuses a work model with a price above the total supply through the module
// validation it runs (x/modelregistry GenesisState.Validate, then Model.ValidateBasic and ValidatePrices), before
// CheckMainnetModels: under an id outside the decided table, each of the three prices one above the bound is
// refused and named, and the three at the bound are accepted; under a decided id, the bound refuses the record
// before the decided prices are compared.
func TestMainnetGenesisRefusesAPriceAboveTheTotalSupply(t *testing.T) {
	const bound = modelregistrytypes.MaxPriceUdndr
	over, at := fmt.Sprint(bound+1), fmt.Sprint(bound)
	for _, tc := range []struct {
		name, fee, out, in string
		want               string // empty: accepted
	}{
		{"the three at the bound", at, at, at, ""},
		{"a fee one above the bound", over, "500000", "125000", "min_job_fee_udndr must not exceed the total supply"},
		{"an output price one above the bound", "1000", over, "125000", "price_out_per_mtok_udndr must not exceed the total supply"},
		{"an input price one above the bound", "1000", at, over, "price_in_per_mtok_udndr must not exceed the total supply"},
		{"the largest prices", "18446744073709551615", "18446744073709551615", "18446744073709551615", "must not exceed the total supply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			f.table["modelregistry_models"].([]any)[0] = pricedModel(t, "text-16gb", 1, tc.fee, tc.out, tc.in)
			_, err := f.build(t)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "module validation")
			require.ErrorContains(t, err, tc.want)
		})
	}

	f := newMainnetFixture(t)
	text := f.table["modelregistry_models"].([]any)[0].(map[string]any)
	require.Equal(t, mainnetTestTextModel, text["id"], "premise: the fixture's text model is under a decided id")
	text["price_out_per_mtok_udndr"] = over
	_, err := f.build(t)
	require.ErrorContains(t, err, "module validation")
	require.ErrorContains(t, err, "price_out_per_mtok_udndr must not exceed the total supply")
	require.NotContains(t, err.Error(), "carries prices other than the decided ones")
}
