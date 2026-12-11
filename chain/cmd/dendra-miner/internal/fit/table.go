package fit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// figure is a registry uint64: the chain prints one as a string of digits, a file may hold a number.
type figure uint64

func (f *figure) UnmarshalJSON(b []byte) error {
	s := string(bytes.TrimSpace(b))
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return fmt.Errorf("not a whole number of MB: %s", string(b))
	}
	*f = figure(n)
	return nil
}

// ReadTable reads a catalog from JSON: a list of {"id", "min_mem_mb"} and, optionally, "weights_mb" (the size of
// the weights, which gives the entry its own budget, NeedMB), the registry's own field names. It
// serves the benches that run off the chain (`fit --catalog <file>`); the kit's own choice reads the registry
// (RegistryCatalog). A file it cannot read whole is refused whole, and so is an entry without a figure, which
// a pick would read as fitting every card. Its entries pin no settings.
func ReadTable(data []byte) (Table, error) {
	var rows []struct {
		ID        string `json:"id"`
		MinMemMB  figure `json:"min_mem_mb"`
		WeightsMB figure `json:"weights_mb"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadCatalog, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%w: data after the list", ErrBadCatalog)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: the list is empty", ErrBadCatalog)
	}
	t := make(Table, 0, len(rows))
	for _, r := range rows {
		if r.MinMemMB == 0 {
			return nil, fmt.Errorf("%w: %q has no min_mem_mb", ErrBadCatalog, r.ID)
		}
		t = append(t, Entry{ID: r.ID, MinMemMB: uint64(r.MinMemMB), WeightsMB: uint64(r.WeightsMB)})
	}
	return t, nil
}
