package searcher

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/searchdoor"
	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

const (
	forecastsKept = 50
	forecastMax   = 256 << 10 // a forecast has 40 KB
)

// forecast is an answer of the Norwegian Meteorological Institute. It is kept until the time the service gives, then asked again only if it changed:
// both are in its terms.
type forecast struct {
	until   time.Time
	changed string // Last-Modified, as it came
	steps   []forecastStep
}

type forecastStep struct {
	Time time.Time `json:"time"`
	Data struct {
		Instant struct {
			Details struct {
				Temperature *float64 `json:"air_temperature"`
				Wind        float64  `json:"wind_speed"`
			} `json:"details"`
		} `json:"instant"`
		Hour *forecastNext `json:"next_1_hours"`
		Six  *forecastNext `json:"next_6_hours"`
	} `json:"data"`
}

type forecastNext struct {
	Summary struct {
		Symbol string `json:"symbol_code"`
	} `json:"summary"`
	Details struct {
		Rain float64 `json:"precipitation_amount"`
	} `json:"details"`
}

// weather looks the place up in the kit's own list, then asks the Norwegian Meteorological Institute for its forecast. The service sees coordinates with
// four decimals, and not a word of the question.
func (s *Searcher) weather(ctx context.Context, q question) ([]websearch.Result, error) {
	place, ok := FindPlace(q.text)
	if !ok {
		return nil, nil
	}
	address := &url.URL{Scheme: "https", Host: searchdoor.MetNorway, Path: "/weatherapi/locationforecast/2.0/compact",
		RawQuery: "lat=" + fourDecimals(place.Lat) + "&lon=" + fourDecimals(place.Lon)}
	f, err := s.forecast(ctx, q.job, address)
	if err != nil {
		return nil, err
	}
	r := websearch.Result{Title: "Forecast for " + place.String() + ", by the Norwegian Meteorological Institute", Address: address.String()}
	// Whole days only: a line cut in the middle of a figure would lie.
	for lines := forecastLines(f.steps, place.Lon, s.now()); len(lines) > 0; lines = lines[:len(lines)-1] {
		r.Text = strings.Join(lines, "\n")
		if kept, ok := websearch.CleanResult(r, nil); ok && kept.Text == r.Text {
			return []websearch.Result{r}, nil
		}
	}
	return nil, errUnavailable
}

func fourDecimals(x float64) string { return strconv.FormatFloat(x, 'f', 4, 64) }

func (s *Searcher) forecast(ctx context.Context, job string, address *url.URL) (forecast, error) {
	key := address.RawQuery
	s.mu.Lock()
	kept, known := s.forecasts[key]
	s.mu.Unlock()
	if known && s.now().Before(kept.until) {
		return kept, nil
	}
	header := http.Header{}
	if known && kept.changed != "" {
		header.Set("If-Modified-Since", kept.changed)
	}
	p, err := s.fetch(ctx, metNorway, job, address, "json", header)
	if err != nil {
		return forecast{}, err
	}
	if p.body != nil {
		var a struct {
			Properties struct {
				Steps few[forecastStep] `json:"timeseries"`
			} `json:"properties"`
		}
		if len(p.body) > forecastMax || json.Unmarshal(p.body, &a) != nil || len(a.Properties.Steps) == 0 {
			return forecast{}, errUnavailable
		}
		kept = forecast{steps: a.Properties.Steps, changed: p.header.Get("Last-Modified")}
	} else if !known {
		return forecast{}, errUnavailable
	}
	kept.until = s.now().Add(10 * time.Minute)
	if at, err := http.ParseTime(p.header.Get("Expires")); err == nil && at.Before(s.now().Add(24*time.Hour)) {
		kept.until = at
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.forecasts) >= forecastsKept {
		clear(s.forecasts)
	}
	s.forecasts[key] = kept
	return kept, nil
}

// forecastLines writes what the weather is now, then one line for each day. The days are those of the place, to the nearest
// hour of its longitude: the service gives no time zone.
func forecastLines(steps []forecastStep, lon float64, now time.Time) []string {
	zone := time.FixedZone("", int(math.Round(lon/15))*3600)
	type dayOf struct {
		name       string
		low, high  float64
		rain, wind float64
		covered    time.Time
	}
	var days []*dayOf
	var lines []string
	for _, step := range steps {
		if step.Data.Instant.Details.Temperature == nil || step.Time.Before(now.Add(-2*time.Hour)) {
			continue
		}
		temperature, wind := *step.Data.Instant.Details.Temperature, step.Data.Instant.Details.Wind
		next, hours := step.Data.Hour, 1
		if next == nil {
			next, hours = step.Data.Six, 6
		}
		if len(lines) == 0 {
			line := fmt.Sprintf("At %s UTC: %.0f°C, wind %.0f m/s", step.Time.UTC().Format("15:04 on 2 January"), temperature, wind)
			if next != nil && next.Summary.Symbol != "" {
				line += ", " + symbolWords(next.Summary.Symbol)
			}
			lines = append(lines, line+".")
		}
		name := step.Time.In(zone).Format("Mon 2 Jan")
		if len(days) == 0 || days[len(days)-1].name != name {
			days = append(days, &dayOf{name: name, low: temperature, high: temperature})
		}
		d := days[len(days)-1]
		d.low, d.high, d.wind = min(d.low, temperature), max(d.high, temperature), max(d.wind, wind)
		if next != nil && !step.Time.Before(d.covered) {
			d.rain += next.Details.Rain
			d.covered = step.Time.Add(time.Duration(hours) * time.Hour)
		}
	}
	for _, d := range days[:min(len(days), 9)] {
		lines = append(lines, fmt.Sprintf("%s: %.0f to %.0f°C, rain %.1f mm, wind %.0f m/s", d.name, d.low, d.high, d.rain, d.wind))
	}
	return lines
}

// symbolWords writes the service's name of a picture as words: "lightrainshowers_day" is "light rain showers".
func symbolWords(symbol string) string {
	symbol, _, _ = strings.Cut(symbol, "_")
	return strings.Join(strings.Fields(strings.NewReplacer("light", " light ", "heavy", " heavy ", "rain", " rain ", "snow", " snow ", "sleet", " sleet ",
		"showers", " showers ", "and", " and ", "thunder", " thunder ", "clearsky", "clear sky", "partlycloudy", "partly cloudy").Replace(symbol)), " ")
}
