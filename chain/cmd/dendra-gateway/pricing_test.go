package main

import (
	"math"
	"testing"
)

// Bench of the price of a free question (pricing.go): the registry formula on the genesis prices
// (chain/app/genesis_mainnet_models.go::decidedModelPrices), the minimum fee, the overflow,
// and a model the free tier cannot price.

func priced(minFee, in, out int64) modelInfo {
	return modelInfo{id: "m", kind: "MODEL_KIND_TEXT", minFee: minFee, priceIn: in, priceOut: out, priced: true}
}

func TestQuestionFeeOnTheGenesisPrices(t *testing.T) {
	text8 := priced(1_000, 250_000, 1_000_000)
	text48 := priced(3_000, 750_000, 3_000_000)
	for _, c := range []struct {
		name          string
		in, out, want int64
		m             modelInfo
	}{
		// ceil(10 x 250000 / 1e6) + ceil(2048 x 1e6 / 1e6) = 3 + 2048
		{"text-8gb, a line", 10, 2048, 2_051, text8},
		// ceil(12000 x 250000 / 1e6) + 2048 = 3000 + 2048
		{"text-8gb, a full prompt", 12_000, 2048, 5_048, text8},
		// ceil(10 x 750000 / 1e6) + 2048 x 3 = 8 + 6144
		{"text-48gb, a line", 10, 2048, 6_152, text48},
		{"text-48gb, a full prompt", 12_000, 2048, 15_144, text48},
		// the minimum fee wins on a short answer
		{"the minimum fee", 1, 1, 1_000, text8},
		{"one token in, the ceiling", 1, 100, 10, priced(10, 1, 1)}, // ceil(1/1e6)+ceil(100/1e6) = 2 < 10
	} {
		got, ok := questionFee(c.in, c.out, c.m)
		if !ok || got != c.want {
			t.Errorf("%s: fee %d %v, want %d", c.name, got, ok, c.want)
		}
	}
}

func TestQuestionFeeRefusals(t *testing.T) {
	for _, c := range []struct {
		name    string
		in, out int64
		m       modelInfo
	}{
		{"not priced", 10, 10, modelInfo{kind: "MODEL_KIND_TEXT", minFee: 1, priceIn: 1, priceOut: 1}},
		{"no input", 0, 10, priced(1, 1, 1)},
		{"no output", 10, 0, priced(1, 1, 1)},
		{"overflow", math.MaxInt64 / 2, math.MaxInt64 / 2, priced(1, math.MaxInt64, math.MaxInt64)},
		{"a minimum fee at the edge", 1, 1, priced(math.MaxInt64, 1, 1)},
	} {
		if fee, ok := questionFee(c.in, c.out, c.m); ok {
			t.Errorf("%s: fee %d accepted", c.name, fee)
		}
	}
}

func TestReadModelInfo(t *testing.T) {
	full := map[string]any{"kind": "MODEL_KIND_TEXT", "min_job_fee_udndr": "1000", "price_in_per_mtok_udndr": "250000",
		"price_out_per_mtok_udndr": "1000000", "param_count": "8000000000", "license": "apache-2.0"}
	info := readModelInfo("text-8gb", full)
	if !info.priced || info.minFee != 1_000 || info.priceIn != 250_000 || info.priceOut != 1_000_000 ||
		info.paramCount != 8_000_000_000 || info.license != "apache-2.0" {
		t.Errorf("readModelInfo = %+v", info)
	}
	camel := map[string]any{"kind": "MODEL_KIND_TEXT", "minJobFeeUdndr": "1", "priceInPerMtokUdndr": "1", "priceOutPerMtokUdndr": "1"}
	if !readModelInfo("x", camel).priced {
		t.Error("the camelCase fields are not read")
	}
	for name, change := range map[string]func(map[string]any){
		"a price absent (proto3 omits zero)": func(m map[string]any) { delete(m, "price_in_per_mtok_udndr") },
		"a price zero":                       func(m map[string]any) { m["min_job_fee_udndr"] = "0" },
		"a price not a number":               func(m map[string]any) { m["price_out_per_mtok_udndr"] = "1e6" },
		"a price negative":                   func(m map[string]any) { m["price_out_per_mtok_udndr"] = "-1" },
		"an image model":                     func(m map[string]any) { m["kind"] = "MODEL_KIND_IMAGE" },
	} {
		m := map[string]any{}
		for k, v := range full {
			m[k] = v
		}
		change(m)
		if readModelInfo("x", m).priced {
			t.Errorf("%s: priced", name)
		}
	}
}
