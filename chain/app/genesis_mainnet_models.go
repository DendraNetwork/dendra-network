package app

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/cosmos/cosmos-sdk/codec"

	jobstypes "github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// CheckMainnetModels refuses a mainnet state that does not enforce its model registry (G68). The chain pays
// for inference, and only an enforced registry binds a job, its draws and its commits to a model whose
// artifacts every operator can check: so `enforce_model_registry` must be on, a miner must be able to
// declare a model (`max_served_models` above 0), and at the initial height there must be a text model to
// open jobs on and a judge and an embedding model in force to freeze on them. A work model under a decided id
// carries exactly its three decided prices (checkDecidedModelPrices), and the memory each model asks is held to the
// cards and machines the kit seats (checkMainnetModelMemory). The record rules of each model are the module's
// (`x/modelregistry/types/genesis.go::GenesisState.Validate`), run by the module validation before this check.
func CheckMainnetModels(cdc codec.Codec, state map[string]json.RawMessage, initialHeight int64) error {
	var jobs jobstypes.GenesisState
	if err := cdc.UnmarshalJSON(state[jobstypes.ModuleName], &jobs); err != nil {
		return fmt.Errorf("app_state.%s: %w", jobstypes.ModuleName, err)
	}
	if !jobs.Params.EnforceModelRegistry {
		return fmt.Errorf("jobs.params.enforce_model_registry is false: the mainnet enforces its model registry")
	}
	if jobs.Params.MaxServedModels == 0 {
		return fmt.Errorf("jobs.params.max_served_models is 0: no miner could declare a model")
	}
	var reg modelregistrytypes.GenesisState
	if err := cdc.UnmarshalJSON(state[modelregistrytypes.ModuleName], &reg); err != nil {
		return fmt.Errorf("app_state.%s: %w", modelregistrytypes.ModuleName, err)
	}
	inForce := map[modelregistrytypes.ModelKind]bool{}
	for _, m := range reg.Models {
		if m.UsableForJobAt(initialHeight) {
			inForce[m.Kind] = true
		}
	}
	for _, kind := range []modelregistrytypes.ModelKind{
		modelregistrytypes.ModelKind_MODEL_KIND_TEXT,
		modelregistrytypes.ModelKind_MODEL_KIND_JUDGE,
		modelregistrytypes.ModelKind_MODEL_KIND_EMBEDDING,
	} {
		if !inForce[kind] {
			return fmt.Errorf("no %s model active at the initial height %d: modelregistry_models needs a text, a judge and an embedding model", kind, initialHeight)
		}
	}
	if err := checkDecidedModelPrices(reg.Models); err != nil {
		return err
	}
	return checkMainnetModelMemory(reg.Models, initialHeight)
}

// decidedModelPrice is one work model of the mainnet genesis: its prices, in udndr, and the memory of the card class
// its id names.
type decidedModelPrice struct {
	PriceOutPerMtokUdndr uint64
	PriceInPerMtokUdndr  uint64
	MinJobFeeUdndr       uint64
	// ClassMemMb is the GPU memory of the card class the id names, in MB (8 GB is 8 192 MB): the most the model's
	// min_mem_mb may ask (checkMainnetModelMemory).
	ClassMemMb uint64
}

// decidedModelPrices are the prices decided for the work models of the mainnet genesis (R225 and G63), by model id:
// the price per million output tokens; the price per million input tokens, a quarter of it; and the minimum job
// fee, the cost of 1 000 output tokens on that model. 1 DNDR is 1 000 000 udndr. Each id is the card class of one
// text model of the genesis, the GPU memory it is chosen for, carried beside its prices (ClassMemMb), and G7, which
// writes the models of the genesis registry, registers them under exactly these ids. A price changes after the
// genesis by governance (MsgSetModelPrice), never here.
var decidedModelPrices = map[string]decidedModelPrice{
	"text-8gb":  {PriceOutPerMtokUdndr: 1_000_000, PriceInPerMtokUdndr: 250_000, MinJobFeeUdndr: 1_000, ClassMemMb: 8_192},
	"text-12gb": {PriceOutPerMtokUdndr: 1_200_000, PriceInPerMtokUdndr: 300_000, MinJobFeeUdndr: 1_200, ClassMemMb: 12_288},
	"text-24gb": {PriceOutPerMtokUdndr: 2_000_000, PriceInPerMtokUdndr: 500_000, MinJobFeeUdndr: 2_000, ClassMemMb: 24_576},
	"text-32gb": {PriceOutPerMtokUdndr: 2_000_000, PriceInPerMtokUdndr: 500_000, MinJobFeeUdndr: 2_000, ClassMemMb: 32_768},
	"text-48gb": {PriceOutPerMtokUdndr: 3_000_000, PriceInPerMtokUdndr: 750_000, MinJobFeeUdndr: 3_000, ClassMemMb: 49_152},
}

// decidedWeights is the weights file one work model of the mainnet genesis is decided on: the Hugging Face repository,
// the revision it is pinned at (a commit, 40 lowercase hex digits), the file inside that revision, and the SHA-256 of
// the file. These are the values a registry record of that id carries in its weights artifact (hf_repo, hf_revision,
// path, sha256; x/modelregistry/types/model.go::Artifact). EngineTag is the Ollama library tag whose model layer is that
// very file (its digest is the SHA-256 above, read on registry.ollama.ai on 2026-11-24): the name the kit pulls it by.
//
// A service model (the judge, the embedder; decidedServiceWeights) has no Hugging Face file of that SHA-256: its source
// is the blob of the Ollama registry, Registry names the repository of registry.ollama.ai that holds it, and HfRepo,
// HfRevision and Path are empty. A work model has an empty Registry.
type decidedWeights struct {
	HfRepo, HfRevision, Path, Sha256, EngineTag, Registry string
}

// source is where the file of a pin is read: the Hugging Face file of a work model, the registry blob of a service one.
func (w decidedWeights) source() string {
	if w.Registry != "" {
		return "https://registry.ollama.ai/v2/" + w.Registry + "/blobs/sha256:" + w.Sha256
	}
	return "https://huggingface.co/" + w.HfRepo + "/resolve/" + w.HfRevision + "/" + w.Path
}

// decidedModelWeights are the weights files decided for the work models of the mainnet genesis (R213: the huihui-ai
// abliteration of Gemma 4 E4B, Gemma 4 12B and Qwen3.8-27B at Q4, Q6 and Q8, each at a pinned revision), by the ids of
// decidedModelPrices, read on Hugging Face on 2026-11-16 (the genesis model readings of that day, section 3.1,
// kept with the closed record of the genesis registry work). They are the one source the miner kit's model ladder is held to: deploy/hw_probe.sh writes, for each
// tier, the id it serves and this file, and app/genesis_mainnet_kit_models_test.go::TestKitProbeServesTheGenesisModels
// runs the probe on cards of each class and refuses any gap. CheckMainnetModels does not hold a record's artifact to
// this table yet: the genesis registry is written with these files, and the miner serves a model only when the blob its
// engine holds has the SHA-256 of a weights artifact of the record (cmd/dendra-miner/internal/models/serve.go).
var decidedModelWeights = map[string]decidedWeights{
	"text-8gb": {HfRepo: "huihui-ai/Huihui-gemma-4-E4B-it-qat-q4_0-unquantized-abliterated-GGUF",
		HfRevision: "bc37dec4db35ea0fcad97be7a8c6b3f6a499616b",
		Path:       "Huihui-gemma-4-E4B-it-qat-q4_0-unquantized-abliterated-Q4_K.gguf",
		Sha256:     "64434f2da081f912729e5c4732def7303eb5244d3fee493b9675bc4e9af52d4c",
		EngineTag:  "huihui_ai/gemma-4-abliterated:E4b-qat"},
	"text-12gb": {HfRepo: "huihui-ai/Huihui-gemma-4-12B-it-qat-q4_0-unquantized-abliterated-GGUF",
		HfRevision: "2c26f29ecd20b540e66d1f62b5121fb8d251b50b",
		Path:       "Huihui-gemma-4-12B-it-qat-q4_0-unquantized-abliterated-Q4_K.gguf",
		Sha256:     "8cfe39c96b966b2bc99d908315404914e9128fb35e134ca36f1a199507d6da6b",
		EngineTag:  "huihui_ai/gemma-4-abliterated:12b-qat"},
	"text-24gb": {HfRepo: "huihui-ai/Huihui-Qwen3.8-27B-abliterated-GGUF",
		HfRevision: "c4b90228246aef7ecc6cb2be9d80575a911a0f3a",
		Path:       "Huihui-Qwen3.8-27B-abliterated-Q4_K.gguf",
		Sha256:     "6c2c13cef89238c3604d756b07b3ef5fafebbd61095feb8553ff449c95e4c1c6",
		EngineTag:  "huihui_ai/Qwen3.8-abliterated:27b-q4_K_M"},
	"text-32gb": {HfRepo: "huihui-ai/Huihui-Qwen3.8-27B-abliterated-GGUF",
		HfRevision: "c4b90228246aef7ecc6cb2be9d80575a911a0f3a",
		Path:       "Huihui-Qwen3.8-27B-abliterated-Q6_K.gguf",
		Sha256:     "a5c159519d7bdba523578977d649dbfc48f2e47277ec77edd77670003b5b2492",
		EngineTag:  "huihui_ai/Qwen3.8-abliterated:27b-q6_K"},
	"text-48gb": {HfRepo: "huihui-ai/Huihui-Qwen3.8-27B-abliterated-GGUF",
		HfRevision: "c4b90228246aef7ecc6cb2be9d80575a911a0f3a",
		Path:       "Huihui-Qwen3.8-27B-abliterated-Q8_0.gguf",
		Sha256:     "427b9416c2aba9d21da4e90ddac50a2bc8b6d0bfef675af3580a43aa38e000c3",
		EngineTag:  "huihui_ai/Qwen3.8-abliterated:27b-q8_0"},
}

// decidedServiceWeights are the weights files of the service models of the mainnet genesis, the judge and the
// embedder, by the ids the kit serves them under (the judge: cmd/dendra-miner/internal/judgerole/gate.go::DefaultModel;
// the embedder: cmd/dendra-miner/run_verb.go::deployedEmbedModel). Each is the model layer of the Ollama manifest of the
// tag the kit pulls, the very digest the kit pins (deploy/mainnet-miner/docker-compose.yml, DENDRA_JUDGE_PIN of
// judge-model-init and DENDRA_EMBED_PIN of model-init, read 2026-11-25), read again on registry.ollama.ai on 2026-11-30:
// library/qwen3:30b-a3b-instruct-2507-q4_K_M, a manifest of SHA-256 19e422b0..., model layer of 18556685856 bytes;
// library/nomic-embed-text:latest, a manifest of SHA-256 0a109f42..., model layer of 274290656 bytes. No Hugging Face
// file read that day has either digest (nomic-ai/nomic-embed-text-v1.5-GGUF, unsloth/Qwen3-30B-A3B-Instruct-2507-GGUF),
// so the registry blob is the source. app/genesis_mainnet_weights_test.go::TestServiceWeightsAreTheKitPins holds this
// table to the compose file.
var decidedServiceWeights = map[string]decidedWeights{
	"qwen3:30b-a3b-instruct-2507-q4_K_M": {
		Sha256:    "78b329e716e7e9775973d392cd132b1f1ff1c8287a992887caeb6fd6c56ba9cc",
		EngineTag: "qwen3:30b-a3b-instruct-2507-q4_K_M",
		Registry:  "library/qwen3"},
	"nomic-embed-text": {
		Sha256:    "970aa74c0a90ef7482477cf803618e776e173c007bf957f635f1015bfcfef0e6",
		EngineTag: "nomic-embed-text",
		Registry:  "library/nomic-embed-text"},
}

// mainnetWeightsPins is every weights file step 4 measures: the work models of decidedModelWeights and the service
// models of decidedServiceWeights. An id in both tables is refused: one id names one file.
func mainnetWeightsPins() (map[string]decidedWeights, error) {
	pins := make(map[string]decidedWeights, len(decidedModelWeights)+len(decidedServiceWeights))
	for id, w := range decidedModelWeights {
		pins[id] = w
	}
	for id, w := range decidedServiceWeights {
		if _, dup := pins[id]; dup {
			return nil, fmt.Errorf("%s is pinned both as a work model and as a service model", id)
		}
		pins[id] = w
	}
	return pins, nil
}

// judgeCPUFloorMb is the judge's default floor on the CPU, in MB of system RAM: the RAM the kit asks by default of a
// judge machine without a card, the default of MOE_CPU_MIN_RAM_MB in deploy/hw_probe.sh. An operator may lower it
// through DENDRA_MOE_CPU_MIN_RAM_MB down to the probe's hard floor (the clamp line that follows the default), and
// the kit then seats a judge on less. A judge model of the mainnet genesis asks at most this default
// (checkMainnetModelMemory): the genesis rule holds the default, so every machine the kit seats as a judge with its
// default floor can hold it; a machine seated below it, on an operator's override, is not covered.
// app/genesis_mainnet_judge_floor_test.go::TestJudgeCPUFloorIsTheProbeFloor runs the probe's own lines in an empty
// environment and holds this value to theirs.
const judgeCPUFloorMb = 26_000

// smallestDecidedClass is the smallest card class of decidedModelPrices and its id; between two ids of one class, the
// first in byte order, so the answer does not depend on the order of the map.
func smallestDecidedClass() (string, uint64) {
	id, mb := "", uint64(0)
	for k, d := range decidedModelPrices {
		if id == "" || d.ClassMemMb < mb || (d.ClassMemMb == mb && k < id) {
			id, mb = k, d.ClassMemMb
		}
	}
	return id, mb
}

// checkMainnetModelMemory holds the memory each model of the genesis registry asks (min_mem_mb) to the cards and the
// machines the kit seats (R114, follow-up s10 of G8): (1) at least one work model in force at the initial height asks
// at most the smallest card class of decidedModelPrices, so the smallest card the network launches with can serve a
// job from the first block; (2) a work model under a decided id asks at most the class its id names, in force or not;
// (3) every judge model asks at most judgeCPUFloorMb, the RAM the kit asks by default of a judge without a card.
// Embedding models are not held here. Nothing on the chain reads min_mem_mb yet (a follow-up of G8): this rule holds
// the declaration the kit and the operators read.
func checkMainnetModelMemory(models []modelregistrytypes.Model, initialHeight int64) error {
	smallestID, smallest := smallestDecidedClass()
	fits := false
	for _, m := range models {
		switch {
		case modelregistrytypes.IsWorkKind(m.Kind):
			if d, ok := decidedModelPrices[m.Id]; ok && m.MinMemMb > d.ClassMemMb {
				return fmt.Errorf("work model %q asks min_mem_mb %d, above the %d MB of the card class its id names (R225)",
					m.Id, m.MinMemMb, d.ClassMemMb)
			}
			if m.UsableForJobAt(initialHeight) && m.MinMemMb <= smallest {
				fits = true
			}
		case m.Kind == modelregistrytypes.ModelKind_MODEL_KIND_JUDGE:
			if m.MinMemMb > judgeCPUFloorMb {
				return fmt.Errorf("judge model %q asks min_mem_mb %d, above the %d MB of the judge's floor on the CPU (MOE_CPU_MIN_RAM_MB, deploy/hw_probe.sh)",
					m.Id, m.MinMemMb, uint64(judgeCPUFloorMb))
			}
		}
	}
	if !fits {
		return fmt.Errorf("no work model active at the initial height %d asks at most %d MB (min_mem_mb), the smallest card class of the decided models (%s): the smallest card must be able to serve a job (R114)",
			initialHeight, smallest, smallestID)
	}
	return nil
}

// checkDecidedModelPrices refuses a work model of the genesis registry whose id is in decidedModelPrices and whose
// three prices are not exactly the decided ones, and names the id and each gap. A work model whose id the table does
// not hold passes here: the builder judges the form of a genesis, and the rehearsal of the genesis builds one with
// the model it really serves, under the tag of its engine (dendra/onchain-staging/dendra_repetition_genese.py). The
// decided values are judged against the decided table by the mainnet genesis guard (dendra_genesis_garde.sh
// --mainnet), which must refuse a work model outside this table (follow-up s24 of G8, with the guard and the table
// of genesis-values). Judges and embedders carry no price, which the module validation already holds them to.
func checkDecidedModelPrices(models []modelregistrytypes.Model) error {
	for _, m := range models {
		if !modelregistrytypes.IsWorkKind(m.Kind) {
			continue
		}
		want, ok := decidedModelPrices[m.Id]
		if !ok {
			continue
		}
		var gaps []string
		for _, p := range []struct {
			field     string
			got, want uint64
		}{
			{"price_out_per_mtok_udndr", m.PriceOutPerMtokUdndr, want.PriceOutPerMtokUdndr},
			{"price_in_per_mtok_udndr", m.PriceInPerMtokUdndr, want.PriceInPerMtokUdndr},
			{"min_job_fee_udndr", m.MinJobFeeUdndr, want.MinJobFeeUdndr},
		} {
			if p.got != p.want {
				gaps = append(gaps, fmt.Sprintf("%s %d, decided %d", p.field, p.got, p.want))
			}
		}
		if len(gaps) > 0 {
			return fmt.Errorf("work model %q carries prices other than the decided ones (R225, G63): %s", m.Id, strings.Join(gaps, "; "))
		}
	}
	return nil
}
