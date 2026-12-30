package main

import (
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/modelname"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/workloadbudget"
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
	quoteHeight int64 // block that supplied the private floor
	id          string
	name        string
	replaces    string
	aliases     []string
	// The registry history could not be read: aliases may be missing.
	retiredUnread bool
	kind          string
	minFee        int64 // 0 when absent or unreadable
	priceIn       int64
	priceOut      int64
	paramCount    int64
	license       string
	priced        bool // a text model whose three prices were read and are above zero

	weights []string // the hashes that a commit may name (x/modelregistry/types/model.go::WeightsMatch)
}

// readModelInfo reads the registry fields of one work row's model object. A price is read only
// as a whole number; anything else is no price, and the model is not priced.
func readModelInfo(id string, model map[string]any) modelInfo {
	info := modelInfo{id: id, aliases: []string{}}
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
	files, _ := model["artifacts"].([]any)
	foundWeights := false
	for _, file := range files {
		artifact, _ := file.(map[string]any)
		if !foundWeights && artifact["role"] == "ARTIFACT_ROLE_WEIGHTS" {
			repo, _ := gField(artifact, "hf_repo", "hfRepo")
			source, _ := repo.(string)
			info.name = modelname.FromRepo(source)
			foundWeights = true
		}
		if hash, _ := artifact["sha256"].(string); hash != "" && (artifact["role"] == "ARTIFACT_ROLE_WEIGHTS" || artifact["role"] == "ARTIFACT_ROLE_ADAPTER") {
			info.weights = append(info.weights, hash)
		}
	}
	info.priced = okMin && okIn && okOut && info.kind == "MODEL_KIND_TEXT"
	return info
}

// questionFee is the escrow of one question of in input tokens and at most outMax output tokens
// on the model, and false when the model is not priced, a count is not above zero, or the fee
// does not fit in an int64.
func questionFee(inTok, outMax int64, m modelInfo) (int64, bool) {
	if !m.priced {
		return 0, false
	}
	return workloadbudget.QuestionFee(inTok, outMax, m.minFee, m.priceIn, m.priceOut)
}

// promptTokens is the input estimate the gateway has always used: about four characters per
// token, at least one (job.go::quickMetered).
func promptTokens(prompt string) int64 {
	return workloadbudget.PromptTokens(prompt)
}
