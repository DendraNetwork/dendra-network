package searcher

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"io"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// The towns of the world with more than 15,000 people, from GeoNames (https://www.geonames.org/), under the licence written
// in places.LICENSE.txt. Package placesgen writes the two files. The list is in the kit so that no service is told where a
// question is about: the weather service gets coordinates.
//
//go:embed places.gz
var placesFile []byte

// PlacesLicense names GeoNames, its licence and what was changed: the licence asks that whoever gets the list gets this too.
//
//go:embed places.LICENSE.txt
var PlacesLicense string

// Place is a town of the list.
type Place struct {
	Name, Region, Country string
	Lat, Lon              float64
}

func (p Place) String() string {
	parts := []string{p.Name}
	for _, more := range []string{p.Region, p.Country} {
		if more != "" && more != parts[len(parts)-1] {
			parts = append(parts, more)
		}
	}
	return strings.Join(parts, ", ")
}

// PlaceForm writes a name the way the list holds it for comparing.
func PlaceForm(name string) string {
	words := strings.Fields(Fold(name))
	for i, w := range words {
		switch w {
		case "st":
			words[i] = "saint"
		case "ste":
			words[i] = "sainte"
		}
	}
	return strings.Join(words, " ")
}

// placeList is the file in memory: the countries by code, then one line for each town, the largest first. A line holds the
// name, the code of the country, the region, its short code, the latitude, the longitude, and every form of the name, between
// semicolons.
type placeList struct {
	countries map[string]string
	towns     []string
}

const placeFields = 7

var places = sync.OnceValue(func() placeList {
	l := placeList{countries: map[string]string{}}
	z, err := gzip.NewReader(bytes.NewReader(placesFile))
	if err != nil {
		return l
	}
	b, err := io.ReadAll(z)
	if err != nil {
		return l
	}
	for line := range strings.Lines(string(b)) {
		line = strings.TrimSuffix(line, "\n")
		switch strings.Count(line, "\t") {
		case 1:
			code, name, _ := strings.Cut(line, "\t")
			l.countries[code] = name
		case placeFields - 1:
			l.towns = append(l.towns, line)
		}
	}
	return l
})

// Other names of a few countries, as people write them.
var countryNames = map[string]string{"US": "usa america united states of america", "GB": "uk britain great britain", "NL": "holland", "AE": "uae emirates", "CZ": "czech republic", "KR": "korea"}

const nameWords = 6 // the longest name looked for

// FindPlace reads the town that a question is about. The longest name wins, then one that follows a word such as "in", then
// one whose region or country is named too, then the largest town. Names bent by a grammar, as in Russian, are not found.
func FindPlace(query string) (Place, bool) {
	words := strings.Fields(PlaceForm(query))
	type at struct{ first, n int }
	names := map[string]at{}
	for i := range words {
		plain := false // one word at least that is not of the lists
		for n := 1; n <= nameWords && i+n <= len(words); n++ {
			w := words[i+n-1]
			plain = plain || !smallWords[w] && !timeWords[w] && !weatherWords[w]
			name := strings.Join(words[i:i+n], " ")
			if _, known := names[name]; plain && !known && (n > 1 || utf8.RuneCountInString(w) > 2 || joined(w)) {
				names[name] = at{i, n}
			}
		}
	}
	// Two capital letters after a town can be the code of a region or a country, in a question that is not all in capitals.
	codes := map[string]bool{}
	if strings.ContainsFunc(query, unicode.IsLower) {
		for w := range strings.FieldsSeq(query) {
			if w = strings.Trim(w, ".,"); len(w) == 2 && w == strings.ToUpper(w) {
				codes[w] = true
			}
		}
	}
	whole := " " + strings.Join(words, " ") + " "
	glued := joined(whole)
	l := places()
	var best []string
	var bestScore [3]int
	for _, line := range l.towns {
		forms := line[strings.LastIndexByte(line, '\t')+1:]
		for form := range strings.SplitSeq(forms, ";") {
			a, ok := names[form]
			score := [3]int{a.n, 0, 0}
			if ok && a.first > 0 && placeBefore[words[a.first-1]] {
				score[1] = 1
			}
			if !ok && glued && joined(form) && utf8.RuneCountInString(form) > 1 && strings.Contains(whole, form) {
				ok, score[0] = true, utf8.RuneCountInString(form)
			}
			if !ok || score[0] < bestScore[0] {
				continue
			}
			f := strings.Split(line, "\t")
			rest := strings.Replace(whole, " "+form+" ", " ", 1)
			country := PlaceForm(l.countries[f[1]])
			switch {
			case f[2] != "" && strings.Contains(rest, " "+PlaceForm(f[2])+" "), codes[f[3]]:
				score[2] = 2
			case country != "" && strings.Contains(rest, " "+country+" "), codes[f[1]], f[1] == "GB" && codes["UK"], hasAny(rest, countryNames[f[1]]):
				score[2] = 1
			}
			if l.isCountry(form) && country != form {
				continue // the country is meant, not a small town elsewhere that bears its name
			}
			if best == nil || larger(score, bestScore) {
				best, bestScore = f, score
			}
		}
	}
	if best == nil {
		return Place{}, false
	}
	lat, errLat := strconv.ParseFloat(best[4], 64)
	lon, errLon := strconv.ParseFloat(best[5], 64)
	return Place{best[0], best[2], l.countries[best[1]], lat, lon}, errLat == nil && errLon == nil
}

func larger(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func hasAny(text, words string) bool {
	for w := range strings.FieldsSeq(words) {
		if len(w) > 2 && w != "united" && w != "states" && w != "great" && strings.Contains(text, " "+w+" ") || w == "uk" && strings.Contains(text, " uk ") {
			return true
		}
	}
	return false
}

func (l placeList) isCountry(form string) bool {
	for _, name := range l.countries {
		if len(name) == len(form) && PlaceForm(name) == form {
			return true
		}
	}
	return false
}
