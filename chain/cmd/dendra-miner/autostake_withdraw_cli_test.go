package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
)

// The fake node's role minimum is 1000 DNDR (query jobs required-stake). An operator's withdrawal is never staked again
// by the automatic staking (the owner's decision on C2): the plan says what changes before the confirmation, and the
// settings are lowered with the withdrawal.

func withdrawalRig(t *testing.T, stake uint64, policy identity.AutoStakePolicy) (*fakeStakeNode, string, *config.Settings) {
	t.Helper()
	n := newFakeStakeNode(t, stakeMachine, stake, 100*units.PerDNDR)
	keydir := t.TempDir()
	if policy.Mode != "" {
		if err := identity.WriteAutoStakePolicy(keydir, policy); err != nil {
			t.Fatal(err)
		}
	}
	return n, keydir, &config.Settings{Network: "bench", AutoStake: true}
}

func target(n uint64) identity.AutoStakePolicy {
	return identity.AutoStakePolicy{Mode: identity.AutoStakeTarget, Target: n * units.PerDNDR}
}

func TestAutoStakeWithdrawalLowersTheTarget(t *testing.T) {
	n, keydir, s := withdrawalRig(t, 2000*units.PerDNDR, target(1800))
	var out bytes.Buffer
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 500*units.PerDNDR, false, &out); rc != exitStopped {
		t.Fatalf("plan rc %d %s", rc, out.String())
	}
	const says = "Auto-stake target lowers to 1500 DNDR; the withdrawn amount will not be staked again."
	if r := replyOf(t, &out); !r.OK || !bytes.Contains([]byte(r.Warning), []byte(says)) {
		t.Fatalf("the plan does not say it before the confirmation: %+v", r)
	}
	if p := identity.ReadAutoStakePolicy(keydir); p != target(1800) {
		t.Fatalf("the plan changed the settings: %+v", p)
	}
	out.Reset()
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 500*units.PerDNDR, true, &out); rc != exitStopped {
		t.Fatalf("send rc %d %s", rc, out.String())
	}
	if p := identity.ReadAutoStakePolicy(keydir); p != target(1500) {
		t.Fatalf("settings after the withdrawal: %+v", p)
	}
	if r := replyOf(t, &out); !bytes.Contains([]byte(r.Result), []byte(says)) {
		t.Fatalf("the result does not say it: %+v", r)
	}
}

func TestAutoStakeWithdrawalAgainstTheMinimum(t *testing.T) {
	// At or above the minimum nothing changes, and no sentence is shown; under it the staking switches off.
	n, keydir, s := withdrawalRig(t, 2000*units.PerDNDR, identity.AutoStakePolicy{Mode: identity.AutoStakeMinimum})
	var out bytes.Buffer
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 500*units.PerDNDR, true, &out); rc != exitStopped {
		t.Fatalf("rc %d %s", rc, out.String())
	}
	if p := identity.ReadAutoStakePolicy(keydir); p.Mode != identity.AutoStakeMinimum {
		t.Fatalf("a withdrawal that keeps the minimum changed the settings: %+v", p)
	}
	out.Reset()
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1000*units.PerDNDR, false, &out); rc != exitStopped {
		t.Fatalf("plan rc %d %s", rc, out.String())
	}
	if r := replyOf(t, &out); !bytes.Contains([]byte(r.Warning), []byte("Auto-stake switches off")) {
		t.Fatalf("the plan does not say the staking switches off: %+v", r)
	}
	out.Reset()
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1000*units.PerDNDR, true, &out); rc != exitStopped {
		t.Fatalf("rc %d %s", rc, out.String())
	}
	if p := identity.ReadAutoStakePolicy(keydir); p.Mode != identity.AutoStakeOff {
		t.Fatalf("a withdrawal under the minimum left %+v", p)
	}
	// A target already under the stake left does not move.
	n2, keydir2, s2 := withdrawalRig(t, 2000*units.PerDNDR, target(1200))
	out.Reset()
	if rc := stakeSend(n2.chain(), stakeMachine, s2, keydir2, "withdraw", 500*units.PerDNDR, true, &out); rc != exitStopped {
		t.Fatalf("rc %d %s", rc, out.String())
	}
	if p := identity.ReadAutoStakePolicy(keydir2); p != target(1200) {
		t.Fatalf("a target under the stake left moved: %+v", p)
	}
}

// The funds a withdrawal frees follow the normal sweep to the wallet: the sweep no longer keeps them for the old target.
func TestAutoStakeSweepAfterAWithdrawalKeepsNothingForTheTarget(t *testing.T) {
	in := sweepBase()
	in.Record.Stake = int64(roleMin + 2*units.PerDNDR) // what a withdrawal of 3 DNDR from a target of roleMin + 5 DNDR leaves
	in.Policy = identity.AutoStakePolicy{Mode: identity.AutoStakeTarget, Target: roleMin + 5*units.PerDNDR}
	full := uint64(3*units.PerDNDR - identity.FeeReserve)
	if amount, line, _ := sweepPlan(in); amount >= full {
		t.Fatalf("control: with the old target the sweep does not keep the deficit: %d %s", amount, line)
	}
	lowered, says := identity.PolicyAfterWithdrawal(in.Policy, uint64(in.Record.Stake), roleMin, true)
	if says == "" {
		t.Fatal("the withdrawal does not lower the target")
	}
	in.Policy = lowered
	if amount, line, code := sweepPlan(in); amount != full || code != exitStopped {
		t.Fatalf("after the withdrawal the sweep still keeps funds for the old target: %d %d %s", amount, code, line)
	}
}

// A minimum of the role that cannot be read is no reason to keep staking: lifting the pause switches the staking off.
func TestAutoStakeWithdrawalWithTheRoleUnread(t *testing.T) {
	off := identity.AutoStakePolicy{Mode: identity.AutoStakeOff}
	// (A withdrawal itself refuses when the params are unread, so only the lifting of a pause reaches this case.)
	var out bytes.Buffer
	n2, keydir2, s2 := withdrawalRig(t, 1500*units.PerDNDR, target(1800))
	if err := os.WriteFile(filepath.Join(n2.dir, "norole"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := identity.BeginStakeWithdrawal(keydir2, identity.WithdrawalMarker{Amount: 500 * units.PerDNDR, Before: 2000 * units.PerDNDR, BeforeRead: true}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if rc := stakeClearPause(n2.chain(), stakeMachine, s2, keydir2, true, &out); rc != exitStopped {
		t.Fatalf("--yes rc %d %s", rc, out.String())
	}
	if p := identity.ReadAutoStakePolicy(keydir2); p != off {
		t.Fatalf("settings after clear-pause with the role unread: %+v", p)
	}
}

// Lowering the settings goes with the fate of the transaction: put back when the chain refuses it, kept when its fate is
// unknown (lowering can never stake the withdrawn funds again).
func TestAutoStakeWithdrawalSettingsFollowTheTransaction(t *testing.T) {
	for _, c := range []struct {
		flag   string
		why    string
		code   int
		want   identity.AutoStakePolicy
		marker bool
	}{
		{"refuse", "the transaction is not recorded as executed", exitFailed, target(1800), false},
		{"txfail", "the transaction may have been sent", exitFailed, target(1500), true},
		{"txmissing", "the transaction is not recorded as executed", exitFailed, target(1500), true},
		{"txcached", "the transaction is not recorded as executed", exitFailed, target(1500), true},
	} {
		t.Run(c.flag, func(t *testing.T) {
			n, keydir, s := withdrawalRig(t, 2000*units.PerDNDR, target(1800))
			if err := os.WriteFile(filepath.Join(n.dir, c.flag), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			var rc int
			synctest.Test(t, func(t *testing.T) {
				rc = stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 500*units.PerDNDR, true, &out)
			})
			if rc != c.code {
				t.Fatalf("rc %d %s", rc, out.String())
			}
			if reply := replyOf(t, &out); !reply.Unknown || !strings.Contains(reply.Why, c.why) {
				t.Fatalf("reply %+v, want unknown with %q", reply, c.why)
			}
			if p := identity.ReadAutoStakePolicy(keydir); p != c.want {
				t.Fatalf("settings %+v, want %+v", p, c.want)
			}
			m, exists, _ := identity.ReadWithdrawalMarker(keydir)
			if exists != c.marker {
				t.Fatalf("marker exists = %v, want %v", exists, c.marker)
			}
			if (c.flag == "txmissing" || c.flag == "txcached") && m.Tx != stakeHash {
				t.Fatalf("the marker lost the broadcast hash: %+v", m)
			}
		})
	}
}

func TestAutoStakeClearPauseRefusesUnreadableStake(t *testing.T) {
	n, keydir, s := withdrawalRig(t, 2000*units.PerDNDR, target(1500))
	if err := os.WriteFile(filepath.Join(n.dir, "state"), []byte("-1 80000000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	marker := identity.WithdrawalMarker{Amount: 500 * units.PerDNDR, Before: 2000 * units.PerDNDR, BeforeRead: true}
	if err := identity.BeginStakeWithdrawal(keydir, marker); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if rc := stakeClearPause(n.chain(), stakeMachine, s, keydir, true, &out); rc != exitRefused {
		t.Fatalf("rc %d, want refusal: %s", rc, &out)
	}
	if m, exists, readable := identity.ReadWithdrawalMarker(keydir); !exists || !readable || m != marker {
		t.Fatalf("the pause changed: %+v exists=%v readable=%v", m, exists, readable)
	}
	if p := identity.ReadAutoStakePolicy(keydir); p != target(1500) {
		t.Fatalf("the saved policy changed: %+v", p)
	}
}

// Lifting the pause with no hash follows the same rule: the settings take the stake read.
func TestAutoStakeClearPauseLowersTheSettings(t *testing.T) {
	for _, c := range []struct {
		name   string
		stake  uint64
		policy identity.AutoStakePolicy
		want   identity.AutoStakePolicy
	}{
		{"target above the stake read", 1500, target(1800), target(1500)},
		{"stake read under the minimum", 500, identity.AutoStakePolicy{Mode: identity.AutoStakeMinimum}, identity.AutoStakePolicy{Mode: identity.AutoStakeOff}},
		{"nothing to lower", 1500, target(1200), target(1200)},
	} {
		t.Run(c.name, func(t *testing.T) {
			n, keydir, s := withdrawalRig(t, c.stake*units.PerDNDR, c.policy)
			if err := identity.BeginStakeWithdrawal(keydir, identity.WithdrawalMarker{Amount: 500 * units.PerDNDR, Before: 2000 * units.PerDNDR, BeforeRead: true}); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if rc := stakeClearPause(n.chain(), stakeMachine, s, keydir, false, &out); rc != exitStopped {
				t.Fatalf("rc %d %s", rc, out.String())
			}
			r := replyOf(t, &out)
			if (c.want != c.policy) != bytes.Contains([]byte(r.Warning), []byte("Auto-stake")) {
				t.Fatalf("the plan and the change disagree: %+v", r)
			}
			if p := identity.ReadAutoStakePolicy(keydir); p != c.policy {
				t.Fatalf("the plan changed the settings: %+v", p)
			}
			out.Reset()
			if rc := stakeClearPause(n.chain(), stakeMachine, s, keydir, true, &out); rc != exitStopped {
				t.Fatalf("--yes rc %d %s", rc, out.String())
			}
			if p := identity.ReadAutoStakePolicy(keydir); p != c.want {
				t.Fatalf("settings %+v, want %+v", p, c.want)
			}
			if _, exists, _ := identity.ReadWithdrawalMarker(keydir); exists {
				t.Fatal("the marker is still there")
			}
		})
	}
}
