package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
)

// The weights a commit names are the gate's, read under the engine's name of the model: when the engine names it
// otherwise than the registry (OLLAMA_MODEL is not DENDRA_MODEL_ID), a read under the registry id finds nothing,
// and an entry without weights_hash is a commit the chain refuses once the registry is enforced
// (x/jobs/keeper/job_models.go::commitModelAllowed). Under a gate, the daemon reads no weights of its own.
func TestJournalNamesTheGateWeightsUnderTheEngineName(t *testing.T) {
	var mu sync.Mutex
	var shown []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&d)
		mu.Lock()
		shown = append(shown, r.URL.Path+" "+d.Model)
		mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	g := &fixedGate{v: served(8192)}
	m := &miner{model: "text-a", engine: engine{Name: "ollama", Endpoint: srv.URL, Model: "work-engine:q4"}}
	m.serving.gate = g
	m.readWeights()
	if !m.serves() {
		t.Fatalf("not served: %+v", m.serving.verdict)
	}
	e := m.journalEntry("c", "p", m.commitWeights(), "")
	if e["model_id"] != "text-a" || e["weights_hash"] != gateWeights || e["config_hash"] != gateConfig {
		t.Fatalf("entry %v", e)
	}
	configFlagsListed(t, true)
	want := []string{"--model-id", "text-a", "--weights-hash", gateWeights, "--config-hash", gateConfig}
	if f := journalFlags(e); !reflect.DeepEqual(f, want) {
		t.Fatalf("flags %v, want %v", f, want)
	}
	if !reflect.DeepEqual(g.asked, []string{"work:text-a:work-engine:q4"}) {
		t.Fatalf("asked %v", g.asked)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(shown) != 0 || m.whash != "" {
		t.Fatalf("the daemon read weights of its own under a gate: %v (%q)", shown, m.whash)
	}
}

// Without a gate (the mock backend), the daemon reads the weights under the model it names, as before the gate.
func TestJournalWithoutAGateReadsTheWeights(t *testing.T) {
	var shown []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var d struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&d)
		shown = append(shown, r.URL.Path+" "+d.Model)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	m := &miner{model: "text-a", engine: engine{Name: "mock", Endpoint: srv.URL}}
	m.readWeights()
	if !reflect.DeepEqual(shown, []string{"/api/show text-a:latest"}) || m.weightsAt.IsZero() {
		t.Fatalf("shown %v at %v", shown, m.weightsAt)
	}
	m.whash = gateWeights
	if e := m.journalEntry("c", "p", m.commitWeights(), ""); e["weights_hash"] != gateWeights {
		t.Fatalf("entry %v", e)
	}
}
