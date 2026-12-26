package searcher

import (
	"os"
	"strings"
	"testing"
)

func TestFindPlace(t *testing.T) {
	b, err := os.ReadFile("testdata/place_cases.txt")
	if err != nil {
		t.Fatal(err)
	}
	found, none := 0, 0
	for line := range strings.Lines(string(b)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		query, want, named := strings.Cut(strings.TrimSuffix(line, "\n"), "\t")
		p, ok := FindPlace(query)
		if !named {
			if none++; ok {
				t.Errorf("%q names no town, and gives %s", query, p)
			}
			continue
		}
		if found++; !ok {
			t.Errorf("%q: no place, want %s", query, want)
			continue
		}
		got := p.String()
		if town, country, _ := strings.Cut(want, ", "); got != want && !(strings.HasPrefix(got, town+", ") && strings.HasSuffix(got, ", "+country) && !strings.Contains(country, ",")) {
			t.Errorf("%q: %s, want %s", query, got, want)
		}
		if p.Lat < -90 || p.Lat > 90 || p.Lon < -180 || p.Lon > 180 || p.Lat == 0 && p.Lon == 0 {
			t.Errorf("%q: %v", query, p)
		}
	}
	// In a question all in capitals, "in" is not the code of Indiana.
	if p, _ := FindPlace(strings.ToUpper("weather in columbus")); p.Region != "Ohio" {
		t.Error("in capitals:", p)
	}
	if _, ok := FindPlace(""); ok || found < 30 || none < 10 {
		t.Errorf("%d cases with a place, %d without", found, none)
	}
}

func TestTheListsOfWords(t *testing.T) {
	for word, list := range map[string]map[string]bool{"the": smallWords, "tomorrow": timeWords, "rain": weatherWords, "headlines": newsWords, "near": placeBefore} {
		if len(list) < 30 || !list[word] || list["say"] || list["["+word] {
			t.Errorf("the list with %q has %d words", word, len(list))
		}
	}
	if len(timeWords) > 300 || timeWords["rain"] || newsWords["near"] {
		t.Error("a list runs into the next one")
	}
}

func TestTheListOfPlaces(t *testing.T) {
	l := places()
	if len(l.towns) < 30_000 || len(l.countries) < 240 {
		t.Fatalf("%d towns, %d countries", len(l.towns), len(l.countries))
	}
	if len(placesFile) > 1_600_000 {
		t.Errorf("the list takes %d bytes of the program, and the miner downloads them", len(placesFile))
	}
	for _, line := range l.towns {
		f := strings.Split(line, "\t")
		for form := range strings.SplitSeq(f[6], ";") {
			if form == "" || form != PlaceForm(form) {
				t.Fatalf("%q is not written the way a query is: %q", form, line)
			}
		}
		if l.countries[f[1]] == "" {
			t.Errorf("no country for %q", line)
		}
	}
}

func BenchmarkFindPlace(b *testing.B) {
	places()
	for b.Loop() {
		FindPlace("weather forecast for the weekend in Santiago de Compostela and around")
	}
}
