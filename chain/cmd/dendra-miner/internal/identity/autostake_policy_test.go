package identity

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAutoStakePolicyPass(t *testing.T) {
	now := aheadEnd + aheadDay
	cases := []struct {
		name, policy, journal, balance, added string
		registered                            string
		max                                   uint64
		legacyOff, marker                     bool
	}{
		// Money rules: never more than the balance less FeeReserve (20000), and an unreadable balance stakes nothing.
		{name: "balance one above fees stakes one", policy: `{"mode":"target","target_udndr":40000000}`, balance: "20001", added: "1"},
		{name: "balance under fees stakes nothing", policy: `{"mode":"target","target_udndr":40000000}`, balance: "19999"},
		{name: "target at the cap stays within balance less fees", policy: `{"mode":"target","target_udndr":10000000000000}`, balance: "50000000", added: "49980000"},
		{name: "minimum mode stays within balance less fees", balance: "5020000", added: "5000000"},
		{name: "unreadable balance stakes nothing", policy: `{"mode":"target","target_udndr":40000000}`, balance: "garbage"},
		{name: "negative balance stakes nothing", policy: `{"mode":"target","target_udndr":40000000}`, balance: "-5"},
		{name: "unreadable balance stakes nothing at the minimum", balance: "garbage"},
		{name: "target already held stakes nothing", policy: `{"mode":"target","target_udndr":40000000}`, balance: "80000000", registered: "40000000"},
		{name: "target tops up only the missing part", policy: `{"mode":"target","target_udndr":40000000}`, balance: "80000000", registered: "25000000", added: "15000000"},
		{name: "missing policy follows minimum", balance: "80000000", added: "20000000"},
		// A settings file that exists and cannot be trusted pauses the staking (it may have said off): nothing is staked.
		{name: "unreadable policy pauses", policy: "directory", balance: "80000000"},
		{name: "broken policy pauses", policy: `{"mode":"target","target_udndr":40000000`, balance: "80000000"},
		{name: "unrecognized mode pauses", policy: `{"mode":"other","target_udndr":40000000}`, balance: "80000000"},
		{name: "zero target pauses", policy: `{"mode":"target"}`, balance: "80000000"},
		{name: "large target pauses", policy: `{"mode":"target","target_udndr":10000000000001}`, balance: "80000000"},
		{name: "empty policy file pauses", policy: " ", balance: "80000000"},
		{name: "target raises minimum", policy: `{"mode":"target","target_udndr":40000000}`, balance: "80000000", added: "40000000"},
		{name: "target below required stake", policy: `{"mode":"target","target_udndr":10000000}`, balance: "80000000", added: "20000000"},
		{name: "target stays under kit cap", policy: `{"mode":"target","target_udndr":40000000}`, balance: "80000000", added: "28000000", max: 28000000},
		{name: "target keeps fees", policy: `{"mode":"target","target_udndr":40000000}`, balance: "26020000", added: "26000000"},
		{name: "fees alone are not staked", policy: `{"mode":"target","target_udndr":40000000}`, balance: "20000"},
		{name: "off sends nothing", policy: `{"mode":"off"}`, balance: "80000000"},
		{name: "installer opt-out survives missing policy", balance: "80000000", legacyOff: true},
		{name: "explicit minimum enables auto-stake", policy: `{"mode":"minimum"}`, balance: "80000000", added: "20000000", legacyOff: true},
		{name: "pending withdrawal pauses", journal: fmt.Sprintf(`[{"amount_udndr":5000000,"completes_at":%d}]`, now+1), balance: "80000000"},
		{name: "unknown release pauses", journal: `[{"amount_udndr":5000000}]`, balance: "80000000"},
		{name: "broken journal pauses", journal: `[{`, balance: "80000000"},
		{name: "unconfirmed withdrawal pauses", balance: "80000000", marker: true},
		{name: "past release allows staking", journal: fmt.Sprintf(`[{"amount_udndr":5000000,"completes_at":%d}]`, now-1), balance: "80000000", added: "20000000"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.marker {
				touchFile(t, dir, "stake-withdrawal-unconfirmed")
			}
			for name, data := range map[string]string{"auto-stake.json": c.policy, "stake-withdrawals.json": c.journal} {
				if data == "directory" {
					if err := os.Mkdir(filepath.Join(dir, name), 0700); err != nil {
						t.Fatal(err)
					}
				} else if data != "" {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			state, added, _, r, _ := aheadPass(t, now, orDefault(c.registered, "0"), c.balance, func(r *Registrar) {
				r.StakeDir = dir
				r.AutoStake = !c.legacyOff
				if c.max != 0 {
					r.StakeAuto, r.StakeMax = false, c.max
				}
			})
			if added != c.added {
				t.Fatalf("auto-stake added %q, want %q (%s)", added, c.added, state)
			}
			if c.name == "off sends nothing" && (state != TopUpBelow || r.Shortfall == nil || r.Shortfall.OutOfDraws != OutNow) {
				t.Fatalf("stopping below the requirement lost its warning: %s %+v", state, r.Shortfall)
			}
			if c.name == "target keeps fees" && r.Shortfall != nil {
				t.Fatalf("an unmet target above the chain requirement reported ineligibility: %+v", r.Shortfall)
			}
		})
	}
}

// 0 < target <= AutoStakeTargetCap for the target mode; the other modes carry no amount; anything else is no policy.
func TestAutoStakePolicyValid(t *testing.T) {
	for _, c := range []struct {
		p    AutoStakePolicy
		want bool
	}{
		{AutoStakePolicy{}, false},
		{AutoStakePolicy{Mode: "other"}, false},
		{AutoStakePolicy{Mode: AutoStakeMinimum}, true},
		{AutoStakePolicy{Mode: AutoStakeOff}, true},
		{AutoStakePolicy{Mode: AutoStakeMinimum, Target: 1}, false},
		{AutoStakePolicy{Mode: AutoStakeOff, Target: 1}, false},
		{AutoStakePolicy{Mode: AutoStakeTarget}, false},
		{AutoStakePolicy{Mode: AutoStakeTarget, Target: 1}, true},
		{AutoStakePolicy{Mode: AutoStakeTarget, Target: AutoStakeTargetCap}, true},
		{AutoStakePolicy{Mode: AutoStakeTarget, Target: AutoStakeTargetCap + 1}, false},
	} {
		if got := c.p.Valid(); got != c.want {
			t.Errorf("%+v: Valid = %v, want %v", c.p, got, c.want)
		}
		dir := t.TempDir()
		if err := WriteAutoStakePolicy(dir, c.p); (err == nil) != c.want {
			t.Errorf("%+v: WriteAutoStakePolicy error = %v, want valid %v", c.p, err, c.want)
		}
	}
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func TestAutoStakeJournalRetainsPendingWithdrawal(t *testing.T) {
	dir := t.TempDir()
	entries := make([]StakeWithdrawal, 34)
	entries[0] = StakeWithdrawal{Amount: 1, At: 10, Completes: 100}
	for i := 1; i < len(entries); i++ {
		entries[i] = StakeWithdrawal{Amount: 1, At: 20, Completes: 21}
	}
	entries[len(entries)-1].At = 30
	entries[len(entries)-1].Completes = 31
	if err := WriteStakeWithdrawals(dir, entries); err != nil {
		t.Fatal(err)
	}
	if !StakeWithdrawalPending(dir, 32) {
		t.Fatal("the journal dropped the oldest withdrawal while it could still be pending")
	}
}

func TestAutoStakePolicyPayout(t *testing.T) {
	for _, c := range []struct {
		name, mode, stake, initial, want string
	}{
		{"fund the chosen target from earnings", "target", "20000000", wallet2, address},
		{"return earnings at the target", "target", "40000000", address, wallet2},
		{"off returns earnings below minimum", "off", "10000000", address, wallet2},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := arrivalChain{roleMin: "20000000", balance: "80000000", account: true, blockTime: arrivalAt}.start(t)
			policy := fmt.Sprintf(`{"mode":%q,"target_udndr":40000000}`, c.mode)
			if c.mode == "off" {
				policy = `{"mode":"off"}`
			}
			for name, value := range map[string]string{"registered": c.stake, "payout": c.initial, "auto-stake.json": policy} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			r := arrivalRegistrar(nil, nil)
			r.StakeDir = dir
			r.alignWhenDue(Registry(r.Chain, r.ID))
			got, err := os.ReadFile(filepath.Join(dir, "payout"))
			if err != nil || strings.TrimSpace(string(got)) != c.want {
				t.Fatalf("payout = %q, want %q: %v", got, c.want, err)
			}
			updates := txCalls(t, dir, "update-miner")
			if len(updates) != 1 || !strings.HasSuffix(updates[0], "-- dm1x "+address+"  0") {
				t.Fatalf("payout update must carry an empty region and zero stake: %q", updates)
			}
		})
	}
}
