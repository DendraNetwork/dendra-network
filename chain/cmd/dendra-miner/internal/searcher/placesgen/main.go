// Command placesgen writes the list of places of package searcher from three files of GeoNames, downloaded by hand into a
// folder of their own: https://download.geonames.org/export/dump/ cities15000.zip, admin1CodesASCII.txt and countryInfo.txt.
//
//	placesgen <folder of the three files> <folder of package searcher> <day of the download>
package main

import (
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searcher"
)

const (
	source = "https://download.geonames.org/export/dump/"

	// A larger town is known under its names in other languages too; the names of all the others would double the list.
	otherNames = 100_000
)

var scripts = []*unicode.RangeTable{unicode.Latin, unicode.Cyrillic, unicode.Greek, unicode.Arabic, unicode.Hebrew, unicode.Devanagari,
	unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul, unicode.Thai}

// usable leaves out airport codes, letters that spell no word, and scripts the chat is not used in.
func usable(name string) bool {
	upper, latin := true, true
	for _, r := range name {
		switch {
		case unicode.IsDigit(r):
			return false
		case unicode.IsLetter(r):
			if !unicode.In(r, scripts...) {
				return false
			}
			upper, latin = upper && unicode.IsUpper(r), latin && unicode.Is(unicode.Latin, r)
		}
	}
	form := searcher.PlaceForm(name)
	return form != "" && !(latin && upper) && (!latin || len(form) > 2 && strings.ContainsAny(form, "aeiouy"))
}

type town struct {
	line   string
	people int
}

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: placesgen <folder of the GeoNames files> <folder of package searcher> <day of the download>")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(from, to, day string) error {
	cities, err := unzipped(filepath.Join(from, "cities15000.zip"), "cities15000.txt")
	if err != nil {
		return err
	}
	regions, err := os.ReadFile(filepath.Join(from, "admin1CodesASCII.txt"))
	if err != nil {
		return err
	}
	countries, err := os.ReadFile(filepath.Join(from, "countryInfo.txt"))
	if err != nil {
		return err
	}
	var out bytes.Buffer
	for _, f := range rows(countries, 5) {
		fmt.Fprintf(&out, "%s\t%s\n", f[0], f[4])
	}
	region := map[string]string{}
	for _, f := range rows(regions, 2) {
		region[f[0]] = f[1]
	}
	var towns []town
	for _, f := range rows(cities, 19) {
		people, err := strconv.Atoi(f[14])
		lat, errLat := strconv.ParseFloat(f[4], 64)
		lon, errLon := strconv.ParseFloat(f[5], 64)
		if err := errors.Join(err, errLat, errLon); err != nil {
			return err
		}
		forms := []string{searcher.PlaceForm(f[1])}
		names := []string{f[2]}
		if people >= otherNames {
			names = append(names, strings.Split(f[3], ",")...)
		}
		for _, n := range names {
			if form := searcher.PlaceForm(n); usable(n) && !slices.Contains(forms, form) {
				forms = append(forms, form)
			}
		}
		short := "" // the codes of the other countries are not letters that people write
		if f[8] == "US" || f[8] == "AU" {
			short = f[10]
		}
		towns = append(towns, town{fmt.Sprintf("%s\t%s\t%s\t%s\t%.4f\t%.4f\t%s\n", f[1], f[8], region[f[8]+"."+f[10]], short, lat, lon, strings.Join(forms, ";")), people})
	}
	slices.SortStableFunc(towns, func(a, b town) int {
		return cmp.Or(b.people-a.people, strings.Compare(a.line, b.line))
	})
	for _, t := range towns {
		out.WriteString(t.line)
	}
	var packed bytes.Buffer
	z, _ := gzip.NewWriterLevel(&packed, gzip.BestCompression)
	if _, err := z.Write(out.Bytes()); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(to, "places.gz"), packed.Bytes(), 0o644); err != nil {
		return err
	}
	fmt.Printf("%d towns, %d bytes, %d once packed\n", len(towns), out.Len(), packed.Len())
	return os.WriteFile(filepath.Join(to, "places.LICENSE.txt"), []byte(fmt.Sprintf(`places.gz holds data from GeoNames (https://www.geonames.org/), licensed under a Creative Commons Attribution 4.0 License,
see https://creativecommons.org/licenses/by/4.0/. The data is provided "as is", without warranty of accuracy, timeliness or completeness.

Changed from the original: %d towns of more than 15,000 people, their name, region, country and coordinates with four decimals; their names in
other languages for those of more than 100,000 people, in small letters without accents; everything else left out.

Downloaded on %s from %s
cities15000.txt, out of cities15000.zip  sha256 %x
admin1CodesASCII.txt                     sha256 %x
countryInfo.txt                          sha256 %x
`, len(towns), day, source, sha256.Sum256(cities), sha256.Sum256(regions), sha256.Sum256(countries))), 0o644)
}

// rows splits a file of GeoNames into its fields, without the comments.
func rows(b []byte, fields int) (out [][]string) {
	for line := range strings.Lines(string(b)) {
		if f := strings.Split(strings.TrimRight(line, "\r\n"), "\t"); len(f) >= fields && !strings.HasPrefix(line, "#") {
			out = append(out, f)
		}
	}
	return out
}

func unzipped(path, name string) ([]byte, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer z.Close()
	f, err := z.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 64<<20))
	return b, err
}
