package app

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/cosmos/cosmos-sdk/codec"
	codectypes "github.com/cosmos/cosmos-sdk/codec/types"

	modelregistrytypes "github.com/DendraNetwork/dendra-network/chain/x/modelregistry/types"
)

// MainnetGenesisModelsJSON is MainnetGenesisModels in the JSON the chain reads them in (the proto JSON of the module
// genesis, read back by GenesisState's codec), an array with one record per line: the value of modelregistry_models
// in the input table of `dendrad genesis mainnet-build` (dendra/onchain-staging/dendra_genesis_builder_table.py
// --models).
func MainnetGenesisModelsJSON(measures []WeightsMeasure) ([]byte, int, error) {
	models, err := MainnetGenesisModels(measures)
	if err != nil {
		return nil, 0, err
	}
	return genesisModelsJSON(models)
}

func genesisModelsJSON(models []modelregistrytypes.Model) ([]byte, int, error) {
	cdc := codec.NewProtoCodec(codectypes.NewInterfaceRegistry())
	var b bytes.Buffer
	b.WriteString("[\n")
	for i := range models {
		bz, err := cdc.MarshalJSON(&models[i])
		if err != nil {
			return nil, 0, fmt.Errorf("%s: %w", models[i].Id, err)
		}
		if i > 0 {
			b.WriteString(",\n")
		}
		b.Write(bz)
	}
	b.WriteString("\n]\n")
	return b.Bytes(), len(models), nil
}

// WriteMainnetGenesisModels writes the records of the genesis registry, from the measures file of step 4, to a new
// file of mode 0644. Refused, nothing written: a measures file that is missing or does not read
// (ReadMainnetWeightsMeasures), any refusal of MainnetGenesisModels, an output that already exists.
func WriteMainnetGenesisModels(measuresPath, outPath string) ([]byte, int, error) {
	measures, err := ReadMainnetWeightsMeasures(measuresPath, true)
	if err != nil {
		return nil, 0, err
	}
	data, n, err := MainnetGenesisModelsJSON(measures)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return nil, 0, fmt.Errorf("the output %s already exists: nothing is written over it", outPath)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("the output: %w", err)
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("the output %s: %w", outPath, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("the output %s: %w", outPath, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("the output %s: %w", outPath, err)
	}
	return data, n, f.Close()
}

// mainnetEngine is the engine every model of the mainnet genesis is served with: the Ollama the kit runs, the image
// deploy/mainnet-miner/docker-compose.yml pins (x-ollama-image, ollama/ollama:0.34.4 at its digest), named the way the
// miner names the engine it reads (cmd/dendra-miner/internal/engine/version.go::Version, "ollama-" and the version
// the engine answers). The serve gate refuses a machine whose engine is not the record's
// (cmd/dendra-miner/internal/models/serve.go::configuration). app/genesis_mainnet_records_test.go::
// TestMainnetEngineIsTheKitImage holds it to every engine service of the compose file.
const mainnetEngine = "ollama-0.34.4"

// mainnetWeightsFormat is the format of every weights file of the genesis: GGUF, the one format Ollama loads (the
// model_format of both service manifests' config, read on registry.ollama.ai on 2026-11-30, and the .gguf files of
// decidedModelWeights).
const mainnetWeightsFormat = "gguf"

// decidedModelRecord is what a record of the genesis registry holds besides its weights pin (mainnetWeightsPins), its
// measure (WeightsMeasure) and, for a work model, its prices and card class (decidedModelPrices). Each value names
// its source beside it, in decidedModelRecords. Every record is in force from the first block (activate_height 1, the
// initial height of the mainnet genesis, dendra/onchain-staging/dendra_genesis_builder_table.py) and registered there
// (registered_height 1: x/modelregistry/keeper/genesis.go::InitGenesis refuses a height above 1 in an import at
// height 1), with no sunset, no revocation, no replacement and no base model.
//
// MinMemMb is set for a service model only: a work model asks the class its id names, decidedModelPrices' ClassMemMb.
// SourceRepo and SourceRevision are set for a service model only: its file is a blob of the Ollama registry, in no
// Hugging Face repository, and the record's artifact names the repository it was converted from (hf_repo and
// hf_revision are required, x/modelregistry/types/model.go::Artifact.ValidateBasic; nothing else reads them).
// For a service model, hf_repo at hf_revision is the origin of the weights, never where the file is: nothing
// downloads from it. The file served is the Ollama blob the artifact's path names, sha256-<digest>. The miner's serve
// gate checks the judge's blob by its sha256, its size and its merkle root (cmd/dendra-miner/internal/models/
// serve.go::weightsOf). The kit pulls the embedder against DENDRA_EMBED_PIN and DENDRA_EMBED_MANIFEST (model-init in
// deploy/mainnet-miner/docker-compose.yml).
type decidedModelRecord struct {
	Kind                       modelregistrytypes.ModelKind
	ParamCount                 uint64
	MinMemMb                   uint64
	License                    string
	Compute                    modelregistrytypes.ComputeConfig
	SourceRepo, SourceRevision string
}

// The compute configuration of the kit, as deploy/mainnet-miner/docker-compose.yml launches the engines: one
// parallel slot and an f16 KV cache by default (x-engine-slots and x-engine-kv-cache of the work engine, x-judge-slots
// and x-judge-kv-cache of the judge's), no speculative decoding (Ollama runs none, serve.go::configuration). The
// context is the record's: the kit imposes it on every inference (num_ctx, cmd/dendra-miner/internal/engine/engine.go).
// A work model takes 4096, the kit's own safe context, sized so its KV cache fits the headroom of the smallest card
// (cmd/dendra-miner/internal/fit/fit.go::ContextTokens); the judge 4096, the OLLAMA_CONTEXT_LENGTH of its engine
// (ollama-cpu in the compose file); the embedder 8192, the num_ctx of its manifest's params layer
// (library/nomic-embed-text, read 2026-11-30), which the kit does not override (engine.go::embedChecked sends none).
// app/genesis_mainnet_records_test.go::TestDecidedRecordsComputeIsTheKits holds the slots and the cache to the compose
// file and the work context to fit.ContextTokens.
var (
	workCompute  = modelregistrytypes.ComputeConfig{Engine: mainnetEngine, KvCacheType: "f16", ParallelSlots: 1, ContextTokens: 4096}
	judgeCompute = modelregistrytypes.ComputeConfig{Engine: mainnetEngine, KvCacheType: "f16", ParallelSlots: 1, ContextTokens: 4096}
	embedCompute = modelregistrytypes.ComputeConfig{Engine: mainnetEngine, KvCacheType: "f16", ParallelSlots: 1, ContextTokens: 8192}
)

// decidedModelRecords are the records of the genesis registry, by the ids of mainnetWeightsPins, one each.
//
// ParamCount is the count Hugging Face computes on the pinned revision, read on 2026-11-30 from its model API: for a
// work model, gguf.total of the GGUF repository of decidedModelWeights (the file it serves); for a service model,
// safetensors.total of SourceRepo at SourceRevision (the same figure, rounded, as the model_type of its Ollama
// manifest's config: 30.5B, 137M). License is the license of the same repository's card on that revision (apache-2.0
// for all seven; for Gemma 4, the Apache 2.0 text of ai.google.dev/gemma/docs/gemma_4_license, read 2026-11-16).
// The service repositories are those of the genesis model readings of 2026-11-16, section 4 (kept with the closed
// record of the genesis registry work, as decidedModelWeights' readings are); that the
// embedder is v1.5 is read on the registry, where nomic-embed-text:v1.5 has the model layer of :latest.
// The judge asks judgeCPUFloorMb, the RAM the kit asks by default of a judge machine (checkMainnetModelMemory's
// bound). The embedder asks 1024 MB: no rule of the chain or the kit bounds it; it is loaded beside the work model
// inside the headroom the kit keeps off every card (fit.go::BudgetPercent, 15 percent, 1228 MB of the smallest class),
// and 1024 MB holds its 274 290 656-byte file and its context (an open value of the step-4 record, question q3).
var decidedModelRecords = map[string]decidedModelRecord{
	"text-8gb":  {Kind: modelregistrytypes.ModelKind_MODEL_KIND_TEXT, ParamCount: 7_463_013_674, License: "apache-2.0", Compute: workCompute},
	"text-12gb": {Kind: modelregistrytypes.ModelKind_MODEL_KIND_TEXT, ParamCount: 11_907_350_576, License: "apache-2.0", Compute: workCompute},
	"text-24gb": {Kind: modelregistrytypes.ModelKind_MODEL_KIND_TEXT, ParamCount: 27_320_697_856, License: "apache-2.0", Compute: workCompute},
	"text-32gb": {Kind: modelregistrytypes.ModelKind_MODEL_KIND_TEXT, ParamCount: 27_320_697_856, License: "apache-2.0", Compute: workCompute},
	"text-48gb": {Kind: modelregistrytypes.ModelKind_MODEL_KIND_TEXT, ParamCount: 27_320_697_856, License: "apache-2.0", Compute: workCompute},
	"qwen3:30b-a3b-instruct-2507-q4_K_M": {Kind: modelregistrytypes.ModelKind_MODEL_KIND_JUDGE, ParamCount: 30_532_122_624,
		MinMemMb: judgeCPUFloorMb, License: "apache-2.0", Compute: judgeCompute,
		SourceRepo: "Qwen/Qwen3-30B-A3B-Instruct-2507", SourceRevision: "0d7cf23991f47feeb3a57ecb4c9cee8ea4a17bfe"},
	"nomic-embed-text": {Kind: modelregistrytypes.ModelKind_MODEL_KIND_EMBEDDING, ParamCount: 136_731_648,
		MinMemMb: 1024, License: "apache-2.0", Compute: embedCompute,
		SourceRepo: "nomic-ai/nomic-embed-text-v1.5", SourceRevision: "e9b6763023c676ca8431644204f50c2b100d9aab"},
}

// DecidedMainnetCompute is what the record of id in the genesis registry carries for the engine that serves it: its
// kind, its engines and its compute configuration, as MainnetGenesisModels writes them; ok is false for an id with no
// record. It is read by the kit's equivalence test of what the compose file launches
// (cmd/dendra-miner/internal/models/mainnet_compute_test.go).
func DecidedMainnetCompute(id string) (kind modelregistrytypes.ModelKind, engines []string, compute modelregistrytypes.ComputeConfig, ok bool) {
	rec, ok := decidedModelRecords[id]
	if !ok {
		return 0, nil, modelregistrytypes.ComputeConfig{}, false
	}
	return rec.Kind, []string{mainnetEngine}, rec.Compute, true
}

// DecidedMainnetRecordIDs is the ids of decidedModelRecords, in no order.
func DecidedMainnetRecordIDs() []string {
	ids := make([]string, 0, len(decidedModelRecords))
	for id := range decidedModelRecords {
		ids = append(ids, id)
	}
	return ids
}

// MainnetGenesisModels writes the records of the genesis registry from the decided tables and the measures of step 4,
// in byte order of their ids: one record per pinned id, its weights artifact the pin's file with the measure's size
// and merkle root. Refused: an id of the pins without a measure, a measure of an id not pinned or with another
// SHA-256 (readWeightsMeasures), a pinned id without a record or a record without a pin, and any record the module
// itself or the genesis memory rule would refuse (Model.ValidateBasic, checkMainnetModelMemory).
func MainnetGenesisModels(measures []WeightsMeasure) ([]modelregistrytypes.Model, error) {
	pins, err := mainnetWeightsPins()
	if err != nil {
		return nil, err
	}
	return genesisModels(pins, decidedModelRecords, decidedModelPrices, measures)
}

func genesisModels(pins map[string]decidedWeights, records map[string]decidedModelRecord, prices map[string]decidedModelPrice,
	measures []WeightsMeasure) ([]modelregistrytypes.Model, error) {
	byID := map[string]WeightsMeasure{}
	for _, m := range measures {
		if err := checkWeightsMeasure(pins, m); err != nil {
			return nil, err
		}
		if _, dup := byID[m.ID]; dup {
			return nil, fmt.Errorf("%s is measured twice", m.ID)
		}
		byID[m.ID] = m
	}
	for id := range records {
		if _, ok := pins[id]; !ok {
			return nil, fmt.Errorf("%s has a decided record and no weights pin", id)
		}
	}
	var out []modelregistrytypes.Model
	for _, id := range weightsPinIDs(pins) {
		pin, rec := pins[id], records[id]
		m, measured := byID[id]
		if !measured {
			return nil, fmt.Errorf("%s is pinned and not measured: measure its weights file with dendra-genesis-weights --id %s", id, id)
		}
		if _, ok := records[id]; !ok {
			return nil, fmt.Errorf("%s is pinned and has no decided record", id)
		}
		size, err := strconv.ParseUint(m.SizeBytes, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: size_bytes %q: %w", id, m.SizeBytes, err)
		}
		art := modelregistrytypes.Artifact{Path: pin.Path, Sha256: m.Sha256, SizeBytes: size, HfRepo: pin.HfRepo,
			HfRevision: pin.HfRevision, Role: modelregistrytypes.ArtifactRole_ARTIFACT_ROLE_WEIGHTS, MerkleRoot: m.MerkleRoot,
			Format: mainnetWeightsFormat}
		rm := modelregistrytypes.Model{Id: id, Kind: rec.Kind, ParamCount: rec.ParamCount, MinMemMb: rec.MinMemMb,
			ActivateHeight: 1, RegisteredHeight: 1, Engines: []string{mainnetEngine}, License: rec.License, Compute: rec.Compute}
		price, work := prices[id]
		switch {
		case modelregistrytypes.IsWorkKind(rec.Kind) != work:
			return nil, fmt.Errorf("%s: a %s record, and in decidedModelPrices: %t", id, rec.Kind, work)
		case work:
			if rec.MinMemMb != 0 || rec.SourceRepo != "" || rec.SourceRevision != "" || pin.Registry != "" {
				return nil, fmt.Errorf("%s: a work model takes its memory from its class and its file from Hugging Face", id)
			}
			rm.MinMemMb = price.ClassMemMb
			rm.MinJobFeeUdndr, rm.PriceOutPerMtokUdndr, rm.PriceInPerMtokUdndr = price.MinJobFeeUdndr, price.PriceOutPerMtokUdndr, price.PriceInPerMtokUdndr
		default:
			if pin.Registry == "" || pin.HfRepo != "" || rec.SourceRepo == "" {
				return nil, fmt.Errorf("%s: a service model has a registry blob and a source repository", id)
			}
			art.Path = "sha256-" + pin.Sha256
			art.HfRepo, art.HfRevision = rec.SourceRepo, rec.SourceRevision
		}
		rm.Artifacts = []modelregistrytypes.Artifact{art}
		if err := rm.ValidateBasic(); err != nil {
			return nil, err
		}
		out = append(out, rm)
	}
	if err := checkMainnetModelMemory(out, 1); err != nil {
		return nil, err
	}
	return out, nil
}
