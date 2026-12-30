package workmodel

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

//go:generate go run ./generate -write
//go:embed catalog.json
var rawCatalog []byte

// Entry holds the signed download and memory policy. Tier identifies a row of
// the original offline hardware report. Successors leave the probe fields empty.
type Entry struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Tag       string   `json:"tag"`
	SHA       string   `json:"sha256"`
	Manifest  []string `json:"manifest"`
	Index     string   `json:"index"`
	Class     int64    `json:"class_mib"`
	Threshold int64    `json:"threshold_mib"`
	Need      int64    `json:"need_mib"`
	Disk      int      `json:"disk_gib"`
	Small     *bool    `json:"small"`
	Measure   string   `json:"measure"`
	Tier      int      `json:"tier"`
	Weights   int      `json:"weights_mib"`
	Repo      string   `json:"repo"`
	Revision  string   `json:"revision"`
	File      string   `json:"file"`
}

var catalog = loadCatalog(rawCatalog)

func loadCatalog(data []byte) []Entry {
	var entries []Entry
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&entries); err != nil || dec.Decode(new(any)) != io.EOF || len(entries) == 0 {
		panic("cannot read the signed work model catalog")
	}
	id := regexp.MustCompile("^[a-z0-9][a-z0-9._-]{0,62}$")
	label := regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9 ._-]{0,95}$")
	tag := regexp.MustCompile("^([A-Za-z0-9][A-Za-z0-9._-]*/)?[A-Za-z0-9][A-Za-z0-9._-]*:[A-Za-z0-9][A-Za-z0-9._-]*$")
	hex := regexp.MustCompile("^[0-9a-f]{64}$")
	seen := map[string]bool{}
	var highest int64
	classes := map[int64]int64{}
	source := regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._/-]+$")
	for _, e := range entries {
		if !id.MatchString(e.ID) || !label.MatchString(e.Name) || !tag.MatchString(e.Tag) ||
			seen[e.ID] || seen[e.Tag] || !hex.MatchString(e.SHA) || !hex.MatchString(e.Index) ||
			len(e.Manifest) < 2 || !slices.Contains(e.Manifest, e.SHA) || e.Measure == "" || e.Small == nil ||
			e.Need <= 0 || e.Need > e.Threshold || e.Threshold > e.Class || !validMB(e.Class) || e.Disk < 1 || e.Disk > 999999 ||
			e.ID == "unread" || e.ID == "insufficient" || e.ID == "auto" {
			panic(fmt.Sprintf("invalid signed work model %q", e.ID))
		}
		seen[e.ID], seen[e.Tag] = true, true
		if e.Tier != 0 {
			if e.Threshold <= highest || classes[e.Class] != 0 || e.Tier < 1 || e.Weights < 1 || !source.MatchString(e.Repo) || !source.MatchString(e.File) || !source.MatchString(e.Revision) {
				panic("invalid hardware probe row for " + e.ID)
			}
			highest, classes[e.Class] = e.Threshold, e.Threshold
		}
		for i, d := range e.Manifest {
			if !hex.MatchString(d) || slices.Contains(e.Manifest[:i], d) {
				panic("invalid manifest for " + e.ID)
			}
		}
	}
	for _, e := range entries {
		if classes[e.Class] != e.Threshold {
			panic("missing memory threshold for " + e.ID)
		}
	}
	return entries
}

func Entries() []Entry { return slices.Clone(catalog) }
func Lookup(id string) Entry {
	for _, e := range catalog {
		if e.ID == id {
			return e
		}
	}
	return Entry{}
}

var modelWord = regexp.MustCompile(`[a-zA-Z0-9_][a-zA-Z0-9_./-]*(:[a-zA-Z0-9_.-]+)?`)

// Display renders a human report. A model id may be a prefix of another
// id, so replace only complete names, including the engine's default tag.
func Display(line string) string {
	return modelWord.ReplaceAllStringFunc(line, func(word string) string {
		name := strings.TrimSuffix(word, ".")
		for _, e := range catalog {
			if name == e.ID || name == e.Tag || name == e.ID+":latest" {
				return e.Name + word[len(name):]
			}
		}
		return word
	})
}

type cardClass struct {
	mb   int64
	id   string
	need int64
}

func cardClasses() []cardClass {
	var result []cardClass
	for _, e := range catalog {
		if e.Tier != 0 {
			result = append(result, cardClass{e.Threshold, e.ID, e.Need})
		}
	}
	slices.SortFunc(result, func(a, b cardClass) int { return int(b.mb - a.mb) })
	return result
}
