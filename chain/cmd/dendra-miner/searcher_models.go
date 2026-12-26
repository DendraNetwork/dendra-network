package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
)

// modelSearches says whether this image lets a model search the web: the miner's own list says so, in search_models.json. The
// server that asks opens the search or closes it, model by model.
var modelSearches = func(model string) bool { return listed(searchModelsFile, model) }

// listed says whether a list names a model. A list that cannot be read allows nothing, here as in the miner.
func listed(raw []byte, model string) bool {
	allowed, err := readSearchModels(raw)
	return err == nil && newWebSearch(allowed, "", nil).allows(model)
}

// searchModelsCLI prints, one per line, those of the models given that may search the web with this image. The kit and the rented
// machine ask before they download or start anything: no line means that the search would serve nobody on this machine.
func searchModelsCLI(args []string, out, diagnostic io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(diagnostic, "usage: dendra-miner searcher models <model>...: name at least one model of this machine")
		return exitRefused
	}
	for _, name := range args {
		if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, " \t\r\n") {
			fmt.Fprintf(diagnostic, "searcher models was given %q, which is not the name of a model: write it as the miner's settings do\n", name)
			return exitRefused
		}
	}
	for _, name := range searchable(args) {
		fmt.Fprintln(out, name)
	}
	return 0
}

// searchable keeps, of some models, those that may search the web with this image, each once.
func searchable(models []string) (out []string) {
	for _, name := range models {
		if modelSearches(name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}
