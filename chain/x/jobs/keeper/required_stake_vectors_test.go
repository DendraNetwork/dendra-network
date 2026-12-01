package keeper_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/x/jobs/keeper"
	"github.com/DendraNetwork/dendra-network/chain/x/jobs/types"
)

// The vectors the kit reads too (cmd/dendra-miner/internal/identity/cardstake_test.go::TestRequiredStakeVectors):
// the registration of a miner whose card is attested carries the stake the kit computes, and the chain refuses one
// below requiredStake, so the two must give the same number for the same params and block time.
func TestRequiredStakeSharedVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "cmd", "dendra-miner", "internal", "identity", "testdata", "required_stake_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Vectors []struct {
			Name      string `json:"name"`
			MinStake  string `json:"min_stake"`
			OpenPhase *struct {
				Enabled         bool   `json:"enabled"`
				EntryStakeUdndr string `json:"entry_stake_udndr"`
				RampStartTime   string `json:"ramp_start_time"`
				RampEndTime     string `json:"ramp_end_time"`
				EndTime         string `json:"end_time"`
			} `json:"open_phase"`
			Now  string `json:"now"`
			Want string `json:"want"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Vectors) < 20 {
		t.Fatalf("the vectors are not read: %v (%d)", err, len(doc.Vectors))
	}
	u := func(name, s string) uint64 {
		if s == "" {
			return 0
		}
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatalf("%s: %q", name, s)
		}
		return n
	}
	i := func(name, s string) int64 {
		if s == "" {
			return 0
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatalf("%s: %q", name, s)
		}
		return n
	}
	for _, v := range doc.Vectors {
		p := types.Params{MinStake: u(v.Name, v.MinStake)}
		if o := v.OpenPhase; o != nil {
			p.OpenPhase = &types.OpenPhaseParams{Enabled: o.Enabled, EntryStakeUdndr: u(v.Name, o.EntryStakeUdndr),
				RampStartTime: i(v.Name, o.RampStartTime), RampEndTime: i(v.Name, o.RampEndTime), EndTime: i(v.Name, o.EndTime)}
		}
		if got, want := keeper.RequiredStakeForTest(p, i(v.Name, v.Now)), u(v.Name, v.Want); got != want {
			t.Errorf("%s: requiredStake %d, the vector says %d", v.Name, got, want)
		}
	}
}
