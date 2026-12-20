package identity

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The owner's decision on C2: an operator's withdrawal is never staked again by the automatic staking. The withdrawal
// lowers the saved settings (PolicyAfterWithdrawal); when the chain releases the funds they stay on the key, TopUp adds
// nothing and the sweep pays them to the wallet. The role's minimum is 20 DNDR on this bench.
func TestAutoStakeReleasedWithdrawalIsNotRestaked(t *testing.T) {
	now := aheadEnd + aheadDay
	const roleMin = 20000000
	for _, c := range []struct {
		name       string
		before     uint64 // stake before the withdrawal
		withdrawn  uint64
		policy     AutoStakePolicy
		wantPolicy AutoStakePolicy
		lowered    bool // the withdrawal lowers the settings (false is the control: the settings as they were)
		balance    string
		added      string
	}{
		{name: "target above the stake left drops to it", before: 40000000, withdrawn: 20000000,
			policy: AutoStakePolicy{Mode: AutoStakeTarget, Target: 40000000}, wantPolicy: AutoStakePolicy{Mode: AutoStakeTarget, Target: 20000000}, lowered: true, balance: "20020000"},
		{name: "control: the target left as it was restakes the withdrawal", before: 40000000, withdrawn: 20000000,
			policy: AutoStakePolicy{Mode: AutoStakeTarget, Target: 40000000}, balance: "20020000", added: "20000000"},
		{name: "minimum with the stake left under the minimum switches off", before: 40000000, withdrawn: 25000000,
			policy: AutoStakePolicy{Mode: AutoStakeMinimum}, wantPolicy: AutoStakePolicy{Mode: AutoStakeOff}, lowered: true, balance: "80000000"},
		{name: "control: the minimum left as it was restakes the withdrawal", before: 40000000, withdrawn: 25000000,
			policy: AutoStakePolicy{Mode: AutoStakeMinimum}, balance: "80000000", added: "5000000"},
		{name: "minimum with the stake left at the minimum changes nothing", before: 40000000, withdrawn: 20000000,
			policy: AutoStakePolicy{Mode: AutoStakeMinimum}, wantPolicy: AutoStakePolicy{Mode: AutoStakeMinimum}, lowered: true, balance: "80000000"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			left := c.before - c.withdrawn
			next, says := PolicyAfterWithdrawal(c.policy, left, roleMin, true)
			if c.lowered {
				if next != c.wantPolicy {
					t.Fatalf("the withdrawal leaves %+v, want %+v", next, c.wantPolicy)
				}
				if c.wantPolicy != c.policy && says == "" {
					t.Fatal("the plan does not say the settings change")
				}
				c.policy = next
			}
			if err := WriteAutoStakePolicy(dir, c.policy); err != nil {
				t.Fatal(err)
			}
			journal := fmt.Sprintf(`[{"amount_udndr":%d,"requested_at":%d,"completes_at":%d}]`, c.withdrawn, now-1209600, now-1)
			if err := os.WriteFile(filepath.Join(dir, "stake-withdrawals.json"), []byte(journal), 0600); err != nil {
				t.Fatal(err)
			}
			state, added, _, _, _ := aheadPass(t, now, fmt.Sprint(left), c.balance, func(r *Registrar) { r.StakeDir = dir; r.AutoStake = true })
			if added != c.added {
				t.Fatalf("at release the pass added %q, want %q (%s)", added, c.added, state)
			}
		})
	}
}

// What a withdrawal leaves of the settings, and what the plan says, case by case.
func TestAutoStakePolicyAfterWithdrawal(t *testing.T) {
	const roleMin = 20000000
	target := func(n uint64) AutoStakePolicy { return AutoStakePolicy{Mode: AutoStakeTarget, Target: n} }
	for _, c := range []struct {
		name     string
		cur      AutoStakePolicy
		left     uint64
		read     bool
		want     AutoStakePolicy
		sentence string // a part of the plan's sentence; "" says there is none
	}{
		{"target above the stake left", target(40000000), 30000000, true, target(30000000), "Auto-stake target lowers to 30 DNDR; the withdrawn amount will not be staked again."},
		{"target at the stake left", target(30000000), 30000000, true, target(30000000), ""},
		{"target under the stake left never rises", target(25000000), 30000000, true, target(25000000), ""},
		{"target with the stake left under the minimum", target(40000000), 10000000, true, AutoStakePolicy{Mode: AutoStakeOff}, "switches off"},
		{"minimum with the stake left at the minimum", AutoStakePolicy{Mode: AutoStakeMinimum}, 20000000, true, AutoStakePolicy{Mode: AutoStakeMinimum}, ""},
		{"minimum with the stake left under it", AutoStakePolicy{Mode: AutoStakeMinimum}, 19999999, true, AutoStakePolicy{Mode: AutoStakeOff}, "the minimum would stake the withdrawn amount again"},
		{"nothing left", target(40000000), 0, true, AutoStakePolicy{Mode: AutoStakeOff}, "switches off"},
		{"a reading that failed", target(40000000), 30000000, false, AutoStakePolicy{Mode: AutoStakeOff}, "could not be read"},
		{"off stays off", AutoStakePolicy{Mode: AutoStakeOff}, 10000000, true, AutoStakePolicy{Mode: AutoStakeOff}, ""},
		{"unreadable settings stay paused", AutoStakePolicy{Mode: AutoStakeUnreadable}, 10000000, true, AutoStakePolicy{Mode: AutoStakeUnreadable}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, says := PolicyAfterWithdrawal(c.cur, c.left, roleMin, c.read)
			if got != c.want || (c.sentence == "") != (says == "") || !strings.Contains(says, c.sentence) {
				t.Fatalf("got %+v %q, want %+v %q", got, says, c.want, c.sentence)
			}
			if got.Mode == AutoStakeTarget && got.Target > c.cur.Target {
				t.Fatalf("the target rose from %d to %d", c.cur.Target, got.Target)
			}
		})
	}
}

// A snapshot puts the settings file back as it was, absent included.
func TestAutoStakePolicySnapshotRestores(t *testing.T) {
	dir := t.TempDir()
	raw, existed, err := SnapshotAutoStakePolicy(dir)
	if err != nil || existed {
		t.Fatalf("absent file: existed=%v err=%v", existed, err)
	}
	if err := WriteAutoStakePolicy(dir, AutoStakePolicy{Mode: AutoStakeOff}); err != nil {
		t.Fatal(err)
	}
	if err := RestoreAutoStakePolicy(dir, raw, existed); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "auto-stake.json")); !os.IsNotExist(err) {
		t.Fatalf("an absent file was not restored as absent: %v", err)
	}
	if err := WriteAutoStakePolicy(dir, AutoStakePolicy{Mode: AutoStakeTarget, Target: 5000000}); err != nil {
		t.Fatal(err)
	}
	raw, existed, err = SnapshotAutoStakePolicy(dir)
	if err != nil || !existed {
		t.Fatalf("snapshot: existed=%v err=%v", existed, err)
	}
	if err := WriteAutoStakePolicy(dir, AutoStakePolicy{Mode: AutoStakeOff}); err != nil {
		t.Fatal(err)
	}
	if err := RestoreAutoStakePolicy(dir, raw, existed); err != nil {
		t.Fatal(err)
	}
	if p := ReadAutoStakePolicy(dir); p != (AutoStakePolicy{Mode: AutoStakeTarget, Target: 5000000}) {
		t.Fatalf("restored %+v", p)
	}
}
