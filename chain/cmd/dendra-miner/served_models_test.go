package main

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/models"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/status"
)

// What the miner declares comes from the settings' models= line, the embedder the kit computes with, and
// the judge role: on declares the judge in force, off and auto declare none.
func TestServedWishReadsTheSettings(t *testing.T) {
	for judge, want := range map[string]bool{"on": true, "off": false, "auto": false} {
		s, err := config.Parse("dendra-miner.conf", []byte("network=bench\nmodels=text-a, text-b\njudge="+judge+"\n"))
		if err != nil {
			t.Fatal(err)
		}
		w := servedWish(s)
		if !reflect.DeepEqual(w.Work, []string{"text-a", "text-b"}) || w.Embedder != deployedEmbedModel || w.Judge != want {
			t.Fatalf("judge=%s: %+v", judge, w)
		}
	}
}

// `status --json` says what is declared: the last pass is the models block of the state document.
func TestStatusShowsTheDeclaredModels(t *testing.T) {
	b := status.NewBoard()
	r := models.Report{State: models.StateAgreed, Wanted: []string{"text-a"}, Embedder: deployedEmbedModel,
		Declared: []string{deployedEmbedModel, "text-a"}, Planned: []string{deployedEmbedModel, "text-a"}, Skipped: []models.Skip{}}
	if err := b.Set("models", r); err != nil {
		t.Fatal(err)
	}
	d, err := b.Document(nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		State    string   `json:"state"`
		Declared []string `json:"declared"`
	}
	if err := json.Unmarshal(d.Blocks["models"], &got); err != nil {
		t.Fatal(err)
	}
	if got.State != models.StateAgreed || !reflect.DeepEqual(got.Declared, r.Declared) {
		t.Fatalf("models block %s", d.Blocks["models"])
	}
}
