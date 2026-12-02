// Package models is where the model registry (G68) plugs into the miner. Step 0 of G73 writes the types
// and today's behaviour, so that S8's registry changes an implementation, not a shape (G73 section 4). The
// declaration of the served models reads the registry (declare.go); the per-job selector below still reads
// the startup models.
package models

import (
	"os"
	"strings"
)

// Ref is one model the miner serves.
type Ref struct {
	ID          string `json:"id"`
	WeightsHash string `json:"weights_hash"`
	Engine      string `json:"engine"`
	Embedder    string `json:"embedder"`
}

// Selector decides which models the miner serves.
type Selector interface {
	// Served is the list of served models. Today one model, from OLLAMA_MODEL and DENDRA_MODEL_ID (two
	// sources, M5 of the security audit). With G68: the registry's active entries at the height, within
	// the kit's signed digest list, within memory.
	Served() []Ref
	// ForJob is the models one job is judged and embedded with. Today the judge model comes from the
	// worker's own reading (judge_chain.go::judgeModel) and the embedder from the startup settings; with
	// G68 both are the job's own (job.judge_model_id, job.embed_model_id), fixed when the job opened.
	ForJob(job Job) (JobModels, error)
}

// Job is what ForJob reads of a job. The fields G68 adds are empty until then.
type Job struct {
	ID, ModelID, JudgeModelID, EmbedModelID string
}

// JobModels are the models of one job, and where each came from.
type JobModels struct {
	Served, Judge, Embedder string
	Source                  string
}

// Startup is today's selector: the model named at startup.
type Startup struct {
	Model, Engine, Embedder string
}

// FromEnv reads today's model settings.
func FromEnv() Startup {
	model := os.Getenv("DENDRA_MODEL_ID")
	if model == "" {
		model = os.Getenv("OLLAMA_MODEL")
	}
	return Startup{Model: strings.TrimSpace(model), Engine: os.Getenv("OLLAMA_ENDPOINT"), Embedder: os.Getenv("DENDRA_EMBED_API_MODEL")}
}

// Served is the startup model, or none.
func (s Startup) Served() []Ref {
	if s.Model == "" {
		return nil
	}
	return []Ref{{ID: s.Model, Engine: s.Engine, Embedder: s.Embedder}}
}

// ForJob returns the startup models: the job's own fields are not read before G68.
func (s Startup) ForJob(job Job) (JobModels, error) {
	return JobModels{Served: s.Model, Embedder: s.Embedder, Source: "startup"}, nil
}
