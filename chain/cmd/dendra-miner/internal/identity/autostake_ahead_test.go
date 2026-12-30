package identity

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The stake ahead (the abuse review of the chain, the cliff of day 30, C4): the draw leaves out an
// identity of 0 one second after the welcome's ramp starts, and an identity staked exactly at the stake required at
// the moment a minute later, since the required stake rises each second. So a pass stakes the stake the chain will
// require 48 hours ahead, and before the ramp the stake of its start plus 48 hours, from the first day.

const (
	aheadDay  = int64(86400)
	aheadRamp = arrivalAt + 29*aheadDay // the ramp of the welcome starts 29 days after the arrival, on day 30
	aheadEnd  = aheadRamp + 30*aheadDay // and reaches the role's minimum 30 days later
	ahead48h  = int64(48 * 3600)
)

// aheadRequired is the chain's required stake on the bench's ramp, for a role minimum of 20 DNDR.
func aheadRequired(at int64) uint64 {
	switch {
	case at <= aheadRamp:
		return 0
	case at >= aheadEnd:
		return 20000000
	}
	return uint64(20000000 * (at - aheadRamp) / (aheadEnd - aheadRamp))
}

func aheadPass(t *testing.T, blockTime int64, registered, balance string, setup func(*Registrar)) (string, string, string, *Registrar, string) {
	t.Helper()
	var log bytes.Buffer
	dir := arrivalChain{roleMin: "20000000", balance: balance, account: true, blockTime: blockTime, rampStart: aheadRamp, rampEnd: aheadEnd}.start(t)
	if err := os.WriteFile(filepath.Join(dir, "registered"), []byte(registered), 0600); err != nil {
		t.Fatal(err)
	}
	r := arrivalRegistrar(&log, nil)
	if setup != nil {
		setup(r)
	}
	st := r.TopUp()
	b, _ := os.ReadFile(filepath.Join(dir, "added.log"))
	return st, strings.TrimSpace(string(b)), calls(t, dir), r, log.String()
}

// Each pass stakes what the chain will require 48 hours ahead; before the ramp, what it will require 48 hours after
// the ramp starts. Within the balance less the fees, and never past the role's minimum.
func TestAutoStakeStakesAhead(t *testing.T) {
	now40 := aheadRamp + 10*aheadDay
	cases := []struct {
		name               string
		blockTime          int64
		registered, budget string
		state, added       string
		at                 int64
	}{
		{"day 1: the stake of day 30 is prepared", arrivalAt, "0", "30000000", TopUpStaked, fmt.Sprint(aheadRequired(aheadRamp + ahead48h)), aheadRamp + ahead48h},
		{"in the ramp, staked at the stake of the moment: completed to 48 hours ahead", now40, fmt.Sprint(aheadRequired(now40)), "30000000", TopUpStaked, fmt.Sprint(aheadRequired(now40+ahead48h) - aheadRequired(now40)), now40 + ahead48h},
		{"the end of the ramp within 48 hours: the role's minimum", aheadEnd - aheadDay, "0", "50000000", TopUpStaked, "20000000", aheadEnd + aheadDay},
		{"past the ramp: the role's minimum and no more", aheadEnd + aheadDay, "0", "50000000", TopUpStaked, "20000000", aheadEnd + aheadDay + ahead48h},
		{"day 1, part funded: what the balance allows, and the shortfall said", arrivalAt, "0", "1020000", TopUpUnfunded, "1000000", aheadRamp + ahead48h},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, added, cl, _, log := aheadPass(t, c.blockTime, c.registered, c.budget, nil)
			if st != c.state || added != c.added {
				t.Fatalf("%s, added %q (want %s, %s)\n%s", st, added, c.state, c.added, log)
			}
			if !strings.Contains(cl, fmt.Sprintf("--at-time %d ", c.at)) {
				t.Fatalf("the required stake was not read for %d\n%s", c.at, cl)
			}
		})
	}
}

// What is missing is logged once and kept for the state document (Registrar.Shortfall): how much, and
// whether the identity is out of the draws now or will be before the time read.
func TestAutoStakeSaysTheShortfall(t *testing.T) {
	now40 := aheadRamp + 10*aheadDay
	cases := []struct {
		name               string
		blockTime          int64
		registered, budget string
		setup              func(*Registrar)
		state              string
		want               *Shortfall
		line               string
	}{
		{"day 1, no coin: out of the draws when the ramp starts", arrivalAt, "0", "0", nil, TopUpUnfunded,
			&Shortfall{Missing: aheadRequired(aheadRamp + ahead48h), OutOfDraws: OutBy, By: aheadRamp + ahead48h, RampStart: aheadRamp}, "The welcome's ramp starts at"},
		{"in the ramp at 0: out of the draws now", now40, "0", "0", nil, TopUpUnfunded,
			&Shortfall{Missing: aheadRequired(now40 + ahead48h), OutOfDraws: OutNow, By: now40 + ahead48h}, "it is out of the work draws now"},
		{"in the ramp at the stake of the moment: out before 48 hours", now40, fmt.Sprint(aheadRequired(now40)), "20000", nil, TopUpUnfunded,
			&Shortfall{Missing: aheadRequired(now40+ahead48h) - aheadRequired(now40), OutOfDraws: OutBy, By: now40 + ahead48h}, "it leaves the work draws before"},
		{"held 48 hours ahead: nothing missing", now40, fmt.Sprint(aheadRequired(now40 + ahead48h)), "0", nil, TopUpHeld, nil, ""},
		{"auto-stake off, day 1", arrivalAt, "0", "0", func(r *Registrar) { r.AutoStake = false }, TopUpBelow,
			&Shortfall{Missing: aheadRequired(aheadRamp + ahead48h), OutOfDraws: OutBy, By: aheadRamp + ahead48h, RampStart: aheadRamp}, "Auto-stake is off"},
		{"at an explicit stake_max under the stake ahead", arrivalAt, "500000", "30000000", func(r *Registrar) { r.StakeAuto, r.StakeMax = false, 500000 }, TopUpCapped,
			&Shortfall{Missing: aheadRequired(aheadRamp+ahead48h) - 500000, OutOfDraws: OutBy, By: aheadRamp + ahead48h, RampStart: aheadRamp}, "above stake_max"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st, _, _, r, log := aheadPass(t, c.blockTime, c.registered, c.budget, c.setup)
			if st != c.state {
				t.Fatalf("%s (want %s)\n%s", st, c.state, log)
			}
			if (r.Shortfall == nil) != (c.want == nil) || (c.want != nil && *r.Shortfall != *c.want) {
				t.Fatalf("shortfall %+v, want %+v\n%s", r.Shortfall, c.want, log)
			}
			if !strings.Contains(log, c.line) {
				t.Fatalf("the log does not say %q\n%s", c.line, log)
			}
		})
	}
}

// No earnings have arrived. A transfer is already in the balance before the ramp starts.
func TestAutoStakeTransferBeforeRamp(t *testing.T) {
	for _, c := range []struct {
		name, balance, want string
		cap                 uint64
		enabled             bool
	}{
		{"minimum", "1020000", "1000000", 0, true},
		{"off", "1020000", "", 0, false},
		{"capped", "1020000", "", 1, true},
		{"unread balance", "?", "", 0, true},
		{"bad policy", "1020000", "", 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, added, calls, _, log := aheadPass(t, arrivalAt, "1", c.balance, func(r *Registrar) {
				r.AutoStake, r.StakeAuto, r.StakeMax = c.enabled, c.cap == 0, c.cap
				if c.name == "bad policy" {
					r.StakeDir = t.TempDir()
					if err := os.WriteFile(filepath.Join(r.StakeDir, autoStakeFile), []byte("?"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				r.payoutAt(1, 20000000)
			})
			if added != c.want || (c.name != "bad policy" && !strings.Contains(calls, fmt.Sprintf("--at-time %d ", aheadRamp+ahead48h))) {
				t.Fatalf("added %q, wanted %q: %s", added, c.want, calls)
			}
			if c.name == "bad policy" && (!strings.Contains(log, "paused") || strings.Contains(log, "transfers")) {
				t.Errorf("misleading payout notice: %s", log)
			}
			if c.name == "minimum" {
				for _, word := range []string{"hour", "transfers", "fee", "48 hours", "ramp"} {
					if !strings.Contains(log, word) {
						t.Errorf("missing %q in %s", word, log)
					}
				}
			}
		})
	}
}
