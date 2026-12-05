package telemetry

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// report.schema.json is the field catalogue used to collect, sign and admit
// private inventory into PostgreSQL. Old reports can omit the details object.
//
//go:embed report.schema.json
var reportSchema []byte

type fieldDefinition struct {
	Properties map[string]struct {
		Ref string `json:"$ref"`
	}
	Pattern string
}

var catalogue = func() map[string]fieldDefinition {
	var schema struct {
		Defs map[string]fieldDefinition `json:"$defs"`
	}
	if err := json.Unmarshal(reportSchema, &schema); err != nil {
		panic(err)
	}
	return schema.Defs
}()

type Readings map[string]string

func UnknownReadings(group string) Readings {
	r := Readings{}
	for k := range catalogue[group+"Details"].Properties {
		r[k] = "?"
	}
	return r
}

func (r Readings) Label(k, v string) {
	if v = SafeLabel(v); v != "" {
		r[k] = v
	}
}
func (r Readings) Count(k string, n *int64) {
	if countOK(n) && n != nil {
		r[k] = strconv.FormatInt(*n, 10)
	}
}

var readingPatterns = func() map[string]*regexp.Regexp {
	out := map[string]*regexp.Regexp{}
	for name, spec := range catalogue {
		if strings.HasSuffix(name, "Reading") {
			out[name] = regexp.MustCompile(spec.Pattern)
		}
	}
	return out
}()

func (r Readings) valid(group string) bool {
	for k, v := range r {
		spec := catalogue[group+"Details"].Properties[k]
		name := strings.TrimPrefix(spec.Ref, "#/$defs/")
		re := readingPatterns[name]
		if re == nil || !re.MatchString(v) || (name == "labelReading" && v != "?" && SafeLabel(v) == "") {
			return false
		}
	}
	return true
}

// CardFields also governs the projection of pre-versioned signed hardware reports.
func CardFields() (labels, numbers []string) {
	for k, spec := range catalogue["cardDetails"].Properties {
		switch spec.Ref {
		case "#/$defs/labelReading":
			labels = append(labels, k)
		case "#/$defs/numberReading":
			numbers = append(numbers, k)
		}
	}
	return
}

// InventoryView expands missing fields in stored v1 inventories, including
// inventories recorded before a field was introduced. Stored JSONB can reorder keys.
func InventoryView(body []byte) (map[string]any, error) {
	var p struct{ Hardware map[string]any }
	if err := json.Unmarshal(body, &p); err != nil {
		return nil, err
	}
	h := p.Hardware
	if h == nil {
		h = map[string]any{}
	}
	complete := func(group string, fields map[string]any) {
		extras, _ := fields["details"].(map[string]any)
		if extras == nil {
			extras = map[string]any{}
		}
		for name := range catalogue[group+"Details"].Properties {
			if _, ok := extras[name]; !ok {
				extras[name] = "?"
			}
		}
		fields["details"] = extras
		for name := range catalogue[group].Properties {
			if _, ok := fields[name]; !ok {
				fields[name] = "?"
			}
		}
	}
	complete("hardware", h)
	if cards, ok := h["cards"].([]any); ok {
		for _, card := range cards {
			if c, ok := card.(map[string]any); ok {
				complete("card", c)
			}
		}
	} else if h["cards_state"] == "measured" {
		h["cards"] = []any{}
	}
	if models, ok := h["loaded_models"].([]any); ok {
		rates, ok := h["tokens_per_second"].(map[string]any)
		if !ok {
			rates = map[string]any{}
		}
		for _, v := range models {
			if name, ok := v.(string); ok {
				if _, ok := rates[name]; !ok {
					rates[name] = "?"
				}
			}
		}
		h["tokens_per_second"] = rates
	}
	return h, nil
}
