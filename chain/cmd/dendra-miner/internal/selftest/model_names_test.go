package selftest

import (
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

func TestDoctorModelNames(t *testing.T) {
	for _, e := range workmodel.Entries() {
		r := Report{Checks: []Result{{ID: "C1", Measured: e.ID}}}
		var out strings.Builder
		r.WriteHost(&out)
		raw, readable, _ := strings.Cut(out.String(), "\n")
		if !strings.Contains(raw, e.ID) || strings.Contains(readable, e.ID) || !strings.Contains(readable, e.Name) {
			t.Error(out.String())
		}
	}
}
