package main

import (
	"math"
	"math/big"
)

// The price of a question on a registered model. The registry holds three prices per text or
// image model (chain/proto/dendra/modelregistry/v1/model.proto, Model: min_job_fee_udndr,
// price_in_per_mtok_udndr, price_out_per_mtok_udndr); the chain enforces only the minimum fee at
// opening (chain/x/jobs/keeper/job_models.go::jobModelsAt). The free tier escrows
//
//	fee = max(min_job_fee, ceil(in x price_in / 10^6) + ceil(out_max x price_out / 10^6))
//
// in checked arithmetic: a price that is absent, zero or unreadable, or a fee that does not fit,
// takes the model out of the free tier (zero is not a price).

// modelInfo is one work model in force as the registry describes it.
type modelInfo struct {
	id         string
	kind       string
	minFee     int64 // 0 when absent or unreadable
	priceIn    int64
	priceOut   int64
	paramCount int64
	license    string
	priced     bool // a text model whose three prices were read and are above zero
}

// readModelInfo reads the registry fields of one work row's model object. A price is read only
// as a whole number; anything else is no price, and the model is not priced.
func readModelInfo(id string, model map[string]any) modelInfo {
	info := modelInfo{id: id}
	info.kind, _ = model["kind"].(string)
	info.license, _ = model["license"].(string)
	read := func(keys ...string) (int64, bool) {
		v, present := gField(model, keys...)
		if !present {
			return 0, false
		}
		n, ok := uintField(v)
		return n, ok && n > 0
	}
	minFee, okMin := read("min_job_fee_udndr", "minJobFeeUdndr")
	priceIn, okIn := read("price_in_per_mtok_udndr", "priceInPerMtokUdndr")
	priceOut, okOut := read("price_out_per_mtok_udndr", "priceOutPerMtokUdndr")
	if okMin {
		info.minFee = minFee
	}
	if okIn {
		info.priceIn = priceIn
	}
	if okOut {
		info.priceOut = priceOut
	}
	info.paramCount, _ = read("param_count", "paramCount")
	info.priced = okMin && okIn && okOut && info.kind == "MODEL_KIND_TEXT"
	return info
}

// questionFee is the escrow of one question of in input tokens and at most outMax output tokens
// on the model, and false when the model is not priced, a count is not above zero, or the fee
// does not fit in an int64.
func questionFee(inTok, outMax int64, m modelInfo) (int64, bool) {
	if !m.priced || inTok <= 0 || outMax <= 0 {
		return 0, false
	}
	million := big.NewInt(1_000_000)
	ceilPart := func(tokens, price int64) *big.Int {
		n := new(big.Int).Mul(big.NewInt(tokens), big.NewInt(price))
		n.Add(n, big.NewInt(999_999))
		return n.Quo(n, million)
	}
	fee := new(big.Int).Add(ceilPart(inTok, m.priceIn), ceilPart(outMax, m.priceOut))
	if min := big.NewInt(m.minFee); fee.Cmp(min) < 0 {
		fee = min
	}
	if !fee.IsInt64() || fee.Int64() <= 0 || fee.Int64() == math.MaxInt64 {
		return 0, false
	}
	return fee.Int64(), true
}

// promptTokens is the input estimate the gateway has always used: about four characters per
// token, at least one (job.go::quickMetered).
func promptTokens(prompt string) int64 {
	return max64(1, int64(runeLen(prompt))/4)
}
