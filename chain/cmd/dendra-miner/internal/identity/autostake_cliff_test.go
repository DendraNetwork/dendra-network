package identity

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The mainnet's open phase ends in a cliff: ramp_start_time = ramp_end_time = end_time = genesis + 30 days
// (app/genesis_mainnet_decided_table_test.go), so the required stake goes from 0 to the role's minimum in one second.
// The pass prepares that stake from day 1, as it does before a ramp. RampAhead once took the cliff for a ramp that
// starts past the end of the phase: the pass then read now + 48 hours, held at 0 and said nothing was missing until
// 48 hours before the cliff (the money review of ddea55f, F1).
func TestAutoStakeStakesAheadOfTheMainnetCliff(t *testing.T) {
	cliff := aheadRamp
	pass := func(t *testing.T, blockTime int64, balance string) (string, string, string, *Registrar, string) {
		t.Helper()
		var log bytes.Buffer
		dir := arrivalChain{roleMin: "20000000", balance: balance, account: true, blockTime: blockTime, rampStart: cliff, rampEnd: cliff, cliff: true}.start(t)
		if err := os.WriteFile(filepath.Join(dir, "registered"), []byte("0"), 0600); err != nil {
			t.Fatal(err)
		}
		r := arrivalRegistrar(&log, nil)
		st := r.TopUp()
		b, _ := os.ReadFile(filepath.Join(dir, "added.log"))
		return st, strings.TrimSpace(string(b)), calls(t, dir), r, log.String()
	}
	for _, c := range []struct {
		name      string
		blockTime int64
	}{{"day 1", arrivalAt}, {"49 hours before the cliff", cliff - 49*3600}} {
		t.Run(c.name+": the role's minimum is staked", func(t *testing.T) {
			st, added, cl, _, log := pass(t, c.blockTime, "30000000")
			if st != TopUpStaked || added != "20000000" {
				t.Fatalf("%s, added %q (want %s, 20000000)\n%s", st, added, TopUpStaked, log)
			}
			if !strings.Contains(cl, fmt.Sprintf("--at-time %d ", cliff+ahead48h)) {
				t.Fatalf("the required stake was not read for the cliff plus 48 hours (%d)\n%s", cliff+ahead48h, cl)
			}
		})
	}
	t.Run("day 1, no coin: the shortfall names the cliff", func(t *testing.T) {
		st, _, _, r, log := pass(t, arrivalAt, "0")
		want := Shortfall{Missing: 20000000, OutOfDraws: OutBy, By: cliff + ahead48h, RampStart: cliff}
		if st != TopUpUnfunded || r.Shortfall == nil || *r.Shortfall != want {
			t.Fatalf("%s, shortfall %+v (want %s, %+v)\n%s", st, r.Shortfall, TopUpUnfunded, want, log)
		}
	})
}
