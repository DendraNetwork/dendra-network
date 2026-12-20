package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/identity"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/units"
)

func TestStakeWithdrawRetriesSequenceMismatch(t *testing.T) {
	n, keydir, s := withdrawalRig(t, 2000*units.PerDNDR, target(1800))
	firstWithdrawalReply(t, n, `{"txhash":"`+stakeHash+`","code":32,"raw_log":"account sequence mismatch"}`)
	var out bytes.Buffer
	rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 500*units.PerDNDR, true, &out)
	if reply, calls := replyOf(t, &out), strings.Count(n.log(), "tx jobs unbond-stake"); rc != exitStopped || !reply.Sent || calls != 2 {
		t.Fatalf("exit %d, reply %+v, withdrawal calls %d", rc, reply, calls)
	}
}

func TestStakeWithdrawLocalRefusalRestoresPolicy(t *testing.T) {
	original := target(1800)
	n, keydir, s := withdrawalRig(t, 2000*units.PerDNDR, original)
	t.Setenv(chaincli.GasPriceEnv, "")
	var out bytes.Buffer
	rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 500*units.PerDNDR, true, &out)
	reply := replyOf(t, &out)
	if rc != exitFailed || reply.Sent || reply.Unknown || !strings.Contains(reply.Why, "pays a fee") || n.log() != "" {
		t.Fatalf("exit %d, reply %+v, transaction calls %q", rc, reply, n.log())
	}
	if _, exists, _ := identity.ReadWithdrawalMarker(keydir); exists {
		t.Fatal("the unsent withdrawal left a marker")
	}
	if got := identity.ReadAutoStakePolicy(keydir); got != original {
		t.Fatalf("restored policy %+v, want %+v", got, original)
	}
}

func TestStakeWithdrawMalformedCodeDoesNotRecordHash(t *testing.T) {
	n, keydir, s := withdrawalRig(t, 2000*units.PerDNDR, target(1800))
	firstWithdrawalReply(t, n, `{"txhash":"`+stakeHash+`","code":"unreadable"}`)
	var out bytes.Buffer
	rc := stakeSend(n.chain(), stakeMachine, s, keydir, "withdraw", 500*units.PerDNDR, true, &out)
	reply := replyOf(t, &out)
	marker, exists, readable := identity.ReadWithdrawalMarker(keydir)
	if rc != exitFailed || reply.Sent || !reply.Unknown || !exists || !readable || marker.Tx != "" {
		t.Fatalf("exit %d, reply %+v, marker %+v (exists %v, readable %v)", rc, reply, marker, exists, readable)
	}
}

func TestStakeClearPauseTurnsMinimumOffAtZero(t *testing.T) {
	n, keydir, s := withdrawalRig(t, 0, identity.AutoStakePolicy{Mode: identity.AutoStakeMinimum})
	startWithdrawalPause(t, keydir)
	var out bytes.Buffer
	rc := stakeClearPause(n.chain(), stakeMachine, s, keydir, true, &out)
	if got := identity.ReadAutoStakePolicy(keydir); rc != exitStopped || got.Mode != identity.AutoStakeOff {
		t.Fatalf("exit %d, policy %+v, reply %s", rc, got, &out)
	}
}

func TestStakeClearPauseRequiresTheCreator(t *testing.T) {
	n := newFakeStakeNode(t, "dendra1otherxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", 0, 100*units.PerDNDR)
	keydir := t.TempDir()
	startWithdrawalPause(t, keydir)
	var out bytes.Buffer
	rc := stakeClearPause(n.chain(), stakeMachine, &config.Settings{AutoStake: true}, keydir, true, &out)
	if reply := replyOf(t, &out); rc != exitRefused || !strings.Contains(reply.Why, "key created the miner") {
		t.Fatalf("exit %d, reply %+v", rc, reply)
	}
	if _, exists, _ := identity.ReadWithdrawalMarker(keydir); !exists {
		t.Fatal("the non-creator lifted the pause")
	}
}

func TestStakeClearPauseReportsWriteFailures(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"policy", "settings could not be lowered"},
		{"marker", "pause could not be lifted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, keydir, s := withdrawalRig(t, 500*units.PerDNDR, identity.AutoStakePolicy{Mode: identity.AutoStakeMinimum})
			if tc.name == "policy" {
				startWithdrawalPause(t, keydir)
				unlock, err := identity.LockStake(keydir)
				if err != nil {
					t.Fatal(err)
				}
				unlock()
				if err := os.Chmod(keydir, 0500); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(keydir, 0700); err != nil {
						t.Error(err)
					}
				})
				if f, err := os.CreateTemp(keydir, "probe"); err == nil {
					f.Close()
					t.Skip("the test process can write to a read-only directory")
				}
			} else {
				marker := filepath.Join(keydir, "stake-withdrawal-unconfirmed")
				if err := os.Mkdir(marker, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(marker, "keep"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			rc := stakeClearPause(n.chain(), stakeMachine, s, keydir, true, &out)
			if reply := replyOf(t, &out); rc != exitRefused || !strings.Contains(reply.Why, tc.reason) {
				t.Fatalf("exit %d, reply %+v", rc, reply)
			}
			if _, exists, _ := identity.ReadWithdrawalMarker(keydir); !exists {
				t.Fatal("the failing operation lifted the pause")
			}
		})
	}
}

func firstWithdrawalReply(t *testing.T, n *fakeStakeNode, reply string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(n.dir, "tx-first-reply"), []byte(reply), 0600); err != nil {
		t.Fatal(err)
	}
}

func startWithdrawalPause(t *testing.T, keydir string) {
	t.Helper()
	if err := identity.BeginStakeWithdrawal(keydir, identity.WithdrawalMarker{
		Amount: 500 * units.PerDNDR, Before: 500 * units.PerDNDR, BeforeRead: true,
	}); err != nil {
		t.Fatal(err)
	}
}
