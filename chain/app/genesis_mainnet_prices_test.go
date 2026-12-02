package app

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// The decided prices are R225 and G63, written here from the decision and not from the table: the output price per
// million tokens of each model of the genesis, the input price at a quarter of it, the minimum job fee at the cost
// of 1 000 output tokens (1 000 udndr on the smallest model). 1 DNDR is 1 000 000 udndr. Each id is the card class of
// one of the five text models chosen for the genesis, and carries the memory of that class in MB (8 GB is 8 192 MB),
// the smallest of which is the floor of a work model of the genesis (smallestDecidedClass).
func TestMainnetDecidedModelPricesAreR225AndG63(t *testing.T) {
	const smallest = "text-8gb"
	outPerMtok := map[string]uint64{
		smallest:    1_000_000, // 1.0 DNDR
		"text-12gb": 1_200_000, // 1.2 DNDR
		"text-24gb": 2_000_000, // 2.0 DNDR
		"text-32gb": 2_000_000, // 2.0 DNDR
		"text-48gb": 3_000_000, // 3.0 DNDR
	}
	classMb := map[string]uint64{
		smallest:    8 * 1_024,
		"text-12gb": 12 * 1_024,
		"text-24gb": 24 * 1_024,
		"text-32gb": 32 * 1_024,
		"text-48gb": 48 * 1_024,
	}
	require.Len(t, decidedModelPrices, len(outPerMtok), "the table holds the five decided models and no other")
	for id, out := range outPerMtok {
		got, ok := decidedModelPrices[id]
		require.True(t, ok, "%s has its decided prices", id)
		require.Zero(t, out%4, "%s: a quarter of the output price is exact", id)
		require.Zero(t, out*1_000%1_000_000, "%s: the cost of 1 000 output tokens is exact", id)
		require.Equal(t, decidedModelPrice{PriceOutPerMtokUdndr: out, PriceInPerMtokUdndr: out / 4, MinJobFeeUdndr: out * 1_000 / 1_000_000,
			ClassMemMb: classMb[id]}, got, id)
	}
	require.Equal(t, uint64(1_000), decidedModelPrices[smallest].MinJobFeeUdndr,
		"the minimum of the smallest model, as decided")
	id, mb := smallestDecidedClass()
	require.Equal(t, smallest, id, "the smallest card class")
	require.Equal(t, uint64(8_192), mb, "the smallest card class, 8 GB")
}

// pricedModel is the text model of the mainnet test genesis under another id, with its own weights, at the three
// prices given as decimal strings.
func pricedModel(t *testing.T, id string, n int, fee, out, in string) map[string]any {
	t.Helper()
	raw, err := json.Marshal(mainnetTestModels()[0])
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	m["id"], m["min_job_fee_udndr"], m["price_out_per_mtok_udndr"], m["price_in_per_mtok_udndr"] = id, fee, out, in
	a := m["artifacts"].([]any)[0].(map[string]any)
	a["sha256"], a["merkle_root"] = fmt.Sprintf("%064x", 100+n), fmt.Sprintf("%064x", 200+n)
	return m
}

// A work model of the mainnet genesis under a decided id carries exactly its three decided prices
// (genesis_mainnet_models.go::checkDecidedModelPrices): any price other than the decided one, input price included,
// is refused and named with its model and its gap. The module rules alone would admit every one of these records.
func TestMainnetGenesisRefusesADecidedIdAtOtherPrices(t *testing.T) {
	text := func(f *mainnetFixture) map[string]any {
		return f.table["modelregistry_models"].([]any)[0].(map[string]any)
	}
	for _, tc := range []struct {
		name string
		edit func(f *mainnetFixture)
		want []string
	}{
		{"another output price", func(f *mainnetFixture) { text(f)["price_out_per_mtok_udndr"] = "2000001" },
			[]string{`model registry: work model "` + mainnetTestTextModel + `" carries prices other than the decided ones`,
				"price_out_per_mtok_udndr 2000001, decided 2000000"}},
		{"another input price", func(f *mainnetFixture) { text(f)["price_in_per_mtok_udndr"] = "400000" },
			[]string{"price_in_per_mtok_udndr 400000, decided 500000"}},
		{"an input price at the output price", func(f *mainnetFixture) { text(f)["price_in_per_mtok_udndr"] = "2000000" },
			[]string{"price_in_per_mtok_udndr 2000000, decided 500000"}},
		{"another minimum fee", func(f *mainnetFixture) { text(f)["min_job_fee_udndr"] = "1999" },
			[]string{"min_job_fee_udndr 1999, decided 2000"}},
		{"the prices of another decided model", func(f *mainnetFixture) {
			text(f)["min_job_fee_udndr"], text(f)["price_out_per_mtok_udndr"], text(f)["price_in_per_mtok_udndr"] = "3000", "3000000", "750000"
		}, []string{"price_out_per_mtok_udndr 3000000, decided 2000000", "price_in_per_mtok_udndr 750000, decided 500000",
			"min_job_fee_udndr 3000, decided 2000"}},
		{"an image model under a decided id at other prices", func(f *mainnetFixture) {
			img := pricedModel(t, "text-48gb", 1, "2000", "2000000", "500000")
			img["kind"] = "MODEL_KIND_IMAGE"
			f.table["modelregistry_models"] = append(f.table["modelregistry_models"].([]any), img)
		}, []string{`work model "text-48gb" carries prices other than the decided ones`,
			"price_out_per_mtok_udndr 2000000, decided 3000000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMainnetFixture(t)
			tc.edit(f)
			_, err := f.build(t)
			require.Error(t, err)
			for _, w := range tc.want {
				require.ErrorContains(t, err, w)
			}
		})
	}
}

// A work model whose id the table does not hold passes the builder, at prices of its own: the rehearsal of the
// genesis registers the model it serves under the tag of its engine, and the mainnet genesis guard, not the builder,
// refuses a work model outside the table (follow-up s24 of G8). Text or image, as the only text model or beside a
// decided one.
func TestMainnetGenesisLeavesAnIdOutsideTheTableToTheGuard(t *testing.T) {
	for name, edit := range map[string]func(f *mainnetFixture){
		"the only text model outside the table": func(f *mainnetFixture) {
			f.table["modelregistry_models"].([]any)[0] = pricedModel(t, "text-16gb", 1, "1000", "500000", "125000")
		},
		"a second text model outside the table": func(f *mainnetFixture) {
			f.table["modelregistry_models"] = append(f.table["modelregistry_models"].([]any),
				pricedModel(t, "text-80gb", 1, "1", "7", "7"))
		},
		"an image model outside the table": func(f *mainnetFixture) {
			img := pricedModel(t, "image-model", 1, "2000", "2000000", "500000")
			img["kind"] = "MODEL_KIND_IMAGE"
			f.table["modelregistry_models"] = append(f.table["modelregistry_models"].([]any), img)
		},
	} {
		f := newMainnetFixture(t)
		edit(f)
		_, err := f.build(t)
		require.NoError(t, err, name)
	}
}

// The five decided models, each at its decided prices, make a genesis the builder accepts: one by one as the text
// model, and all five together.
func TestMainnetGenesisAcceptsTheDecidedModels(t *testing.T) {
	ids := make([]string, 0, len(decidedModelPrices))
	for id := range decidedModelPrices {
		ids = append(ids, id)
	}
	require.Len(t, ids, 5)
	priced := func(i int, id string) map[string]any {
		p := decidedModelPrices[id]
		return pricedModel(t, id, i, fmt.Sprint(p.MinJobFeeUdndr), fmt.Sprint(p.PriceOutPerMtokUdndr), fmt.Sprint(p.PriceInPerMtokUdndr))
	}
	all := []any{}
	for i, id := range ids {
		f := newMainnetFixture(t)
		ms := f.table["modelregistry_models"].([]any)
		ms[0] = priced(i, id)
		_, err := f.build(t)
		require.NoError(t, err, id)
		all = append(all, priced(i, id))
	}
	f := newMainnetFixture(t)
	f.table["modelregistry_models"] = append(all, f.table["modelregistry_models"].([]any)[1:]...)
	_, err := f.build(t)
	require.NoError(t, err, "the five decided models together")
}
