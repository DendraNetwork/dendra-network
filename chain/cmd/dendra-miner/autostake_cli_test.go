package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
)

func TestAutoStakeSavePolicy(t *testing.T) {
	dir := t.TempDir()
	n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
	var out bytes.Buffer
	for _, args := range [][]string{{"target"}, {"target", "0"}, {"target", "10000000000001"}, {"off", "1"}, {"unknown"}} {
		if rc := saveStakePolicy(n.chain(), stakeMachine, dir, args, &out); rc == exitStopped {
			t.Fatalf("invalid policy saved: %v", args)
		}
	}
	if rc := saveStakePolicy(n.chain(), stakeMachine, dir, []string{"target", "10000000000000"}, &out); rc != exitStopped {
		t.Fatalf("target at the cap: %d %s", rc, out.String())
	}
	if p := identity.ReadAutoStakePolicy(dir); p.Mode != "target" || p.Target != 10000000000000 {
		t.Fatalf("fresh reader sees %+v", p)
	}
	if rc := saveStakePolicy(n.chain(), "dendra1ownerwallet", dir, []string{"off"}, &out); rc == exitStopped {
		t.Fatal("a different key changed the policy")
	}
	if p := identity.ReadAutoStakePolicy(dir); p.Mode != "target" {
		t.Fatalf("refused save replaced the policy: %+v", p)
	}
	for _, mode := range []string{"off", "minimum"} {
		if rc := saveStakePolicy(n.chain(), stakeMachine, dir, []string{mode}, &out); rc != exitStopped {
			t.Fatalf("save %s: %d %s", mode, rc, out.String())
		}
		if p := identity.ReadAutoStakePolicy(dir); string(p.Mode) != mode || p.Target != 0 {
			t.Fatalf("fresh reader sees %+v after saving %s", p, mode)
		}
	}
}

func TestAutoStakeWithdrawalAbortsWithoutGuard(t *testing.T) {
	dir := t.TempDir()
	n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
	if err := os.Mkdir(filepath.Join(dir, "stake-withdrawal-unconfirmed"), 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if rc := stakeSend(n.chain(), stakeMachine, &config.Settings{Network: "bench"}, dir, "withdraw", 1, true, &out); rc == exitStopped {
		t.Fatalf("withdrawal sent without a writable guard: %s", out.String())
	}
}

func TestAutoStakeSweepKeepsTheChosenTarget(t *testing.T) {
	in := sweepBase()
	in.Policy = identity.AutoStakePolicy{Mode: "target", Target: roleMin + 2000000}
	amount, line, code := sweepPlan(in)
	if amount != 980000 || code != exitStopped {
		t.Fatalf("sweep does not keep the target deficit: %d %d %s", amount, code, line)
	}
	in.AutoStake = false
	if amount, line, code := sweepPlan(in); amount != 980000 || code != exitStopped {
		t.Fatalf("the app's target does not override the installer opt-out: %d %d %s", amount, code, line)
	}
	in.AutoStake = true
	in.Policy = identity.AutoStakePolicy{Mode: "off"}
	in.Record.Stake = int64(roleMin) - 2000000
	amount, line, code = sweepPlan(in)
	if amount != 2980000 || code != exitStopped {
		t.Fatalf("sweep keeps stake even with automatic staking off: %d %d %s", amount, code, line)
	}
}

func TestInstallerReadsPolicyUnderStakeLock(t *testing.T) {
	pointVerbsAt(t, "chain_id=\n")
	previous := os.Args
	defer func() { os.Args = previous }()
	os.Args = []string{"dendra-miner", "stake", "check-policy"}
	if err := applyNetwork("stake"); err != nil {
		t.Errorf("local policy check requires a network: %v", err)
	}
	os.Args[2] = "add"
	if err := applyNetwork("stake"); err == nil {
		t.Error("funding accepted a broken network")
	}
	dir := t.TempDir()
	args := []string{"check-policy", "--keydir", dir}
	if got := captureMinerStdout(t, stakeCLI, args); got != "none\n" {
		t.Fatalf("absent policy: %q", got)
	}
	if err := identity.WriteAutoStakePolicy(dir, identity.AutoStakePolicy{Mode: "target", Target: 2345678}); err != nil {
		t.Fatal(err)
	}
	if got := captureMinerStdout(t, stakeCLI, args); got != "target 2345678\n" {
		t.Fatalf("target: %q", got)
	}
	unlock, err := identity.LockStake(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if rc := stakeCLI(args); rc == 0 {
		t.Fatal("read through an active withdrawal")
	}
}
