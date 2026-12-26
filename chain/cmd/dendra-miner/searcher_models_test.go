package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestTheModelsOfThisMachineThatSearch(t *testing.T) {
	ask := func(args ...string) (int, string, string) {
		var out, said bytes.Buffer
		code := searcherCLI(append([]string{"models"}, args...), &out, &said)
		return code, out.String(), said.String()
	}
	if code, out, said := ask("small:8b", "large:27b"); code != 0 || out != "" || said != "" {
		t.Fatalf("no model has been measured yet, and the answer is code %d, %q, %q", code, out, said)
	}
	before := modelSearches
	defer func() { modelSearches = before }()
	modelSearches = func(model string) bool { return model == "large:27b" || model == "other:12b" }
	if code, out, _ := ask("small:8b", "large:27b", "large:27b"); code != 0 || out != "large:27b\n" {
		t.Fatalf("one model of three may search, and the answer is code %d, %q", code, out)
	}
	if code, out, _ := ask("small:8b"); code != 0 || out != "" {
		t.Fatalf("a model that may not search is not named, and the answer is code %d, %q", code, out)
	}
	for _, wrong := range [][]string{{}, {""}, {"--cards"}, {"large:27b", "a b"}, {"large:27b\nother:12b"}} {
		code, out, said := ask(wrong...)
		if code != exitRefused || out != "" || strings.TrimSpace(said) == "" {
			t.Errorf("%q: code %d, %q, %q", wrong, code, out, said)
		}
	}
}

// The kit asks which models may search, and the miner decides with search_models.json: one list, read the same way.
func TestTheKitReadsTheMinersOwnList(t *testing.T) {
	list := `{"models": [{"model": "large:27b", "measure": "docs/x.md"}, {"model": "other:12b", "measure": "docs/x.md"}]}`
	for _, c := range []struct {
		name, list, model string
		want              bool
	}{
		{"a model of the list", list, "large:27b", true},
		{"another one", list, "other:12b", true},
		{"a model that is not on it", list, "small:4b", false},
		{"a longer name", list, "large:27b-q8", false},
		{"other capitals", list, "Large:27b", false},
		{"no name", list, "", false},
		{"an empty list", `{"models": []}`, "large:27b", false},
		{"one wrong entry", `{"models": [{"model": "large:27b", "measure": "docs/x.md"}, {"model": "other:12b"}]}`, "large:27b", false},
		{"not a list", `large:27b`, "large:27b", false},
	} {
		if got := listed([]byte(c.list), c.model); got != c.want {
			t.Errorf("%s: %v, wanted %v", c.name, got, c.want)
		}
	}
	allowed, err := readSearchModels(searchModelsFile)
	if err != nil {
		t.Fatal("the list of this image is not read:", err)
	}
	for _, m := range allowed {
		if !modelSearches(m.Model) {
			t.Errorf("the miner lets %q search and the kit is told it may not", m.Model)
		}
	}
	// The delivered list can be empty, and then says nothing of who reads it: the same question with a list of this test.
	delivered := searchModelsFile
	t.Cleanup(func() { searchModelsFile = delivered })
	searchModelsFile = []byte(list)
	for model, want := range map[string]bool{"large:27b": true, "other:12b": true, "small:4b": false, "text-12gb": false} {
		if got := modelSearches(model); got != want {
			t.Errorf("the kit is told %v for %q and the miner's list says %v", got, model, want)
		}
	}
}
