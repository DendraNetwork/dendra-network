package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
)

// An uncertain withdrawal (the CLI dies after signing, nothing proves its fate) leaves a marker that pauses the staking.
// It is not a trap: the marker records what was asked, the pass that follows reads the chain by hash, and with no hash
// the operator command shows what was read and lifts only on --yes. Nothing is lifted on a guess.
func TestAutoStakeUnconfirmedWithdrawalHasASafeExit(t *testing.T) {
	s := &config.Settings{Network: "bench"}
	n := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
	keydir := t.TempDir()
	fail := filepath.Join(n.dir, "txfail")
	if err := os.WriteFile(fail, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1*units.PerDNDR, true, &out); rc != exitFailed {
		t.Fatalf("first withdrawal rc %d %s", rc, out.String())
	}
	m, exists, readable := identity.ReadWithdrawalMarker(keydir)
	if !exists || !readable || m.Amount != 1*units.PerDNDR || !m.BeforeRead || m.Before != 500*units.PerDNDR || m.Tx != "" {
		t.Fatalf("the marker does not say what was asked: %+v exists=%v readable=%v", m, exists, readable)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	// Unproven: the staking stays paused at any date, and a second withdrawal is refused with the way out.
	out.Reset()
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1*units.PerDNDR, true, &out); rc == exitStopped {
		t.Fatalf("a second withdrawal was sent over an unproven one: %s", out.String())
	}
	if why := replyOf(t, &out).Why; !strings.Contains(why, "stake clear-pause") {
		t.Fatalf("the refusal does not name the way out: %q", why)
	}
	if got := strings.Count(n.log(), "unbond-stake"); got != 1 {
		t.Fatalf("%d withdrawals reached the node, want 1", got)
	}
	if !identity.StakeWithdrawalPending(keydir, 1<<40) {
		t.Fatal("an unproven withdrawal no longer pauses the staking")
	}
	// The command reads and shows, and lifts nothing without --yes.
	out.Reset()
	if rc := stakeClearPause(n.chain(), stakeMachine, &config.Settings{Network: "bench"}, keydir, false, &out); rc != exitStopped {
		t.Fatalf("clear-pause rc %d %s", rc, out.String())
	}
	r := replyOf(t, &out)
	if !r.OK || r.Result != "" || !strings.Contains(r.Plan, "No transaction hash was recorded") ||
		!strings.Contains(r.Plan, "stake on the chain now is "+units.DNDR(500*units.PerDNDR)) || !strings.Contains(r.Plan, "unchanged") {
		t.Fatalf("clear-pause shows %+v", r)
	}
	if _, exists, _ := identity.ReadWithdrawalMarker(keydir); !exists {
		t.Fatal("clear-pause lifted the marker without --yes")
	}
	// With --yes it lifts, and the withdrawal can be sent again.
	out.Reset()
	if rc := stakeClearPause(n.chain(), stakeMachine, &config.Settings{Network: "bench"}, keydir, true, &out); rc != exitStopped || replyOf(t, &out).Result != "The pause is lifted." {
		t.Fatalf("clear-pause --yes rc %d %s", rc, out.String())
	}
	if identity.StakeWithdrawalPending(keydir, 1<<40) {
		t.Fatal("the pause is still on after clear-pause --yes")
	}
	out.Reset()
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1*units.PerDNDR, true, &out); rc != exitStopped {
		t.Fatalf("withdrawal after the pause was lifted: rc %d %s", rc, out.String())
	}
}

// With the hash of the broadcast in the marker, the chain settles it: executed (journaled with its release time, the
// marker lifted), failed (lifted, nothing journaled), or not returned (nothing lifted, said).
func TestAutoStakeUnconfirmedWithdrawalSettledByHash(t *testing.T) {
	for _, c := range []struct {
		name, flag, journal string
		lifted              bool
		journaled           int
		result, plan        string
	}{
		{name: "executed", lifted: true, journaled: 1, result: "executed"},
		{name: "failed", flag: "txcode5", lifted: true, result: "failed"},
		{name: "not returned", flag: "txmissing", plan: "could not be settled from the chain"},
		{name: "executed but the journal is damaged", journal: "[{", plan: "could not be settled from the chain"},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
			keydir := t.TempDir()
			if c.flag != "" {
				if err := os.WriteFile(filepath.Join(n.dir, c.flag), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.journal != "" {
				if err := os.WriteFile(filepath.Join(keydir, "stake-withdrawals.json"), []byte(c.journal), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := identity.BeginStakeWithdrawal(keydir, identity.WithdrawalMarker{Amount: 1 * units.PerDNDR, Before: 500 * units.PerDNDR, BeforeRead: true, At: 5}); err != nil {
				t.Fatal(err)
			}
			if err := identity.RecordStakeWithdrawalTx(keydir, stakeHash); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if rc := stakeClearPause(n.chain(), stakeMachine, &config.Settings{Network: "bench"}, keydir, false, &out); rc != exitStopped {
				t.Fatalf("clear-pause rc %d %s", rc, out.String())
			}
			r := replyOf(t, &out)
			_, exists, _ := identity.ReadWithdrawalMarker(keydir)
			if exists == c.lifted {
				t.Fatalf("marker exists=%v, want lifted=%v (%+v)", exists, c.lifted, r)
			}
			if c.lifted && !strings.Contains(r.Result, c.result) || !c.lifted && !strings.Contains(r.Plan, c.plan) {
				t.Fatalf("reply %+v", r)
			}
			if c.journal == "" {
				list, err := identity.ReadStakeWithdrawals(keydir)
				if err != nil || len(list) != c.journaled {
					t.Fatalf("journal %v %v, want %d entries", list, err, c.journaled)
				}
				if c.journaled == 1 && (list[0].Tx != stakeHash || list[0].Amount != 1*units.PerDNDR || list[0].Completes != 1926201600) {
					t.Fatalf("journal entry %+v", list[0])
				}
			}
		})
	}
}

// A new withdrawal first settles an earlier unconfirmed one from the chain: with its hash proven executed, the marker
// is lifted and the new withdrawal goes out; without that proof it is refused (TestAutoStakeUnconfirmedWithdrawalHasASafeExit).
func TestAutoStakeSendSettlesAnEarlierMarkerFirst(t *testing.T) {
	s := &config.Settings{Network: "bench"}
	n := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
	keydir := t.TempDir()
	if err := identity.BeginStakeWithdrawal(keydir, identity.WithdrawalMarker{Amount: 1 * units.PerDNDR, Before: 501 * units.PerDNDR, BeforeRead: true}); err != nil {
		t.Fatal(err)
	}
	if err := identity.RecordStakeWithdrawalTx(keydir, stakeHash); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1*units.PerDNDR, true, &out); rc != exitStopped {
		t.Fatalf("rc %d %s", rc, out.String())
	}
	if _, exists, _ := identity.ReadWithdrawalMarker(keydir); exists {
		t.Fatal("the earlier marker is still there")
	}
	if list, err := identity.ReadStakeWithdrawals(keydir); err != nil || len(list) != 2 {
		t.Fatalf("journal %v %v: want the settled withdrawal and the new one", list, err)
	}
}

// The hash is in the marker before the send waits on the chain, so a send that runs out of its budget still leaves
// something to settle.
func TestAutoStakeWithdrawalMarkerKeepsTheHash(t *testing.T) {
	s := &config.Settings{Network: "bench"}
	n := newFakeStakeNode(t, stakeMachine, 500*units.PerDNDR, 100*units.PerDNDR)
	if err := os.WriteFile(filepath.Join(n.dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	oldBudget, oldExit := stakeBudget, stakeExit
	t.Cleanup(func() { stakeBudget, stakeExit = oldBudget, oldExit })
	stakeBudget = 700 * time.Millisecond
	exited := make(chan int, 1)
	stakeExit = func(code int) { exited <- code }
	keydir := t.TempDir()
	var out lockedBuffer
	done := make(chan int, 1)
	go func() {
		done <- stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 1*units.PerDNDR, true, &out)
	}()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("no answer within the budget")
	}
	m, exists, readable := identity.ReadWithdrawalMarker(keydir)
	if !exists || !readable || m.Tx != stakeHash {
		t.Fatalf("the marker does not carry the broadcast hash: %+v exists=%v readable=%v", m, exists, readable)
	}
	if err := os.WriteFile(filepath.Join(n.dir, "release"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the send never finished")
	}
}
