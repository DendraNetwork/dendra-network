//go:build linux

package minerapp

import (
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/workmodel"
)

func TestModelNames(t *testing.T) {
	for _, e := range workmodel.Entries() {
		if got := configuredModels(e.ID); got != e.Name {
			t.Errorf("settings: got %q, want %q", got, e.Name)
		}
		if got := modelList([]any{e.ID}); len(got) != 1 || got[0] != e.Name {
			t.Errorf("engine: got %q, want %q", got, e.Name)
		}
	}
}
