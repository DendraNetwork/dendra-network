package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
)

// The models that may search are data, in search_models.json: every text model that the kit serves, under the name that the
// engine knows, with what its measure found. The machines are all ready, and the server opens the search or closes it, model by
// model: the measure decides what the server opens, not what this image holds. No setting of the miner adds a model, and one
// that is not in the list never searches and says nothing of it.

//go:embed search_models.json
var searchModelsFile []byte

type allowedModel struct {
	Model   string `json:"model"`
	Measure string `json:"measure"` // what it found, or that there is none yet
}

// readSearchModels reads the list. A list with one wrong entry allows nothing.
func readSearchModels(raw []byte) ([]allowedModel, error) {
	var file struct {
		Models []allowedModel `json:"models"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&file); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("the list of the models that may search has more than one part")
	}
	if file.Models == nil {
		return nil, errors.New("the list of the models that may search has no models field")
	}
	seen := map[string]bool{}
	for _, m := range file.Models {
		if m.Model == "" || m.Measure == "" || seen[m.Model] {
			return nil, errors.New("each model that may search needs a name of its own and what its measure found")
		}
		seen[m.Model] = true
	}
	return file.Models, nil
}
