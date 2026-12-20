package identity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

func TestAutoStakeOverflowReadsZero(t *testing.T) {
	const overflow = "99999999999999999999"
	for _, v := range []any{overflow, json.Number(overflow), "-" + overflow, json.Number("-" + overflow)} {
		if got, ok := pyInt(v); got != 0 || ok {
			t.Errorf("pyInt(%T(%s)) = %d, %v; want 0, false", v, v, got, ok)
		}
	}
}

func TestAutoStakeAmbiguousReadsNeverSend(t *testing.T) {
	overCap := fmt.Sprint(uint64(AutoStakeTargetCap) + 1)
	for _, c := range []struct {
		name, stake, balance, creator, minimum, want string
		unreadRegistry, target                       bool
	}{
		{name: "balance overflow at the minimum", stake: "0", balance: "99999999999999999999", want: TopUpNotRead},
		{name: "balance overflow with a target", stake: "0", balance: "99999999999999999999", target: true, want: TopUpNotRead},
		{name: "unreadable registry", stake: "0", unreadRegistry: true, target: true, want: TopUpNotRead},
		{name: "ambiguous registry stake", stake: "1.5", target: true, want: TopUpNotRead},
		{name: "another creator", stake: "0", creator: wallet2, want: TopUpNotCreator},
		{name: "negative stake", stake: "-1", want: TopUpNotRead},
		{name: "required above cap", stake: "0", minimum: overCap, want: TopUpNotRead},
	} {
		t.Run(c.name, func(t *testing.T) {
			minimum, balance := orDefault(c.minimum, "20000000"), orDefault(c.balance, "80000000")
			dir := arrivalChain{required: minimum, roleMin: minimum, balance: balance, account: true, blockTime: aheadEnd + aheadDay, creator: c.creator}.start(t)
			writeStakeFixture(t, dir, "registered", c.stake)
			if c.unreadRegistry {
				touchFile(t, dir, "registry-unread")
			}
			r := arrivalRegistrar(nil, nil)
			r.StakeDir = t.TempDir()
			if c.target {
				writeStakeFixture(t, r.StakeDir, "auto-stake.json", `{"mode":"target","target_udndr":40000000}`)
			}
			got := r.TopUp()
			if sends := txCalls(t, dir, "add-stake"); got != c.want || len(sends) != 0 {
				t.Fatalf("state %q, want %q; add-stake calls: %q", got, c.want, sends)
			}
		})
	}
}

func TestAutoStakeWaitsForTheRecordedIncrease(t *testing.T) {
	dir := arrivalChain{required: "20000000", roleMin: "20000000", balance: "80000000", account: true, blockTime: aheadEnd + aheadDay}.start(t)
	writeStakeFixture(t, dir, "registered", "0")
	touchFile(t, dir, "stale-stake")
	r := arrivalRegistrar(nil, nil)
	r.StakeDir = t.TempDir()
	got := r.TopUp()
	if sends := txCalls(t, dir, "add-stake"); got != TopUpRefused || len(sends) != 1 {
		t.Fatalf("state %q, want %q; add-stake calls: %q", got, TopUpRefused, sends)
	}
}

func TestRevLostAnswerSecondPass(t *testing.T) {
	dir := arrivalChain{required: "20000000", roleMin: "20000000", balance: "80000000", account: true, blockTime: aheadEnd + aheadDay}.start(t)
	writeStakeFixture(t, dir, "registered", "0")
	touchFile(t, dir, "lost-add-answer")
	stakeDir := t.TempDir()
	for pass := 1; pass <= 2; pass++ {
		r := arrivalRegistrar(nil, nil)
		r.StakeDir = stakeDir
		got := r.TopUp()
		if sends := txCalls(t, dir, "add-stake"); got != TopUpAddPending || len(sends) != 1 {
			t.Fatalf("pass %d returned %q, want %q; got %d add-stake calls, want 1", pass, got, TopUpAddPending, len(sends))
		}
	}
}

func TestAutoStakeSettlesTopUpByHash(t *testing.T) {
	dir := arrivalChain{required: "20000000", roleMin: "20000000", balance: "80000000", account: true, blockTime: aheadEnd + aheadDay}.start(t)
	writeStakeFixture(t, dir, "registered", "0")
	touchFile(t, dir, "stale-stake")
	touchFile(t, dir, "tx-height-zero")
	stakeDir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		for pass := 1; pass <= 2; pass++ {
			r := arrivalRegistrar(nil, nil)
			r.StakeDir = stakeDir
			got := r.TopUp()
			if sends := txCalls(t, dir, "add-stake"); len(sends) != 1 {
				t.Fatalf("pass %d returned %q; got %d add-stake calls, want 1", pass, got, len(sends))
			}
		}
	})
	if err := os.Remove(filepath.Join(dir, "tx-height-zero")); err != nil {
		t.Fatal(err)
	}
	writeStakeFixture(t, dir, "registered", "20000000")
	r := arrivalRegistrar(nil, nil)
	r.StakeDir = stakeDir
	if got := r.TopUp(); got != TopUpHeld {
		t.Fatalf("confirmed add-stake left state %q, want %q", got, TopUpHeld)
	}
	if _, err := os.Stat(filepath.Join(stakeDir, "stake-topup-unconfirmed")); !os.IsNotExist(err) {
		t.Fatalf("the resolved marker is still present or unreadable: %v", err)
	}
}

func TestRevRedirectNotCreator(t *testing.T) {
	owner := "dendra1otherxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	for _, c := range []struct{ name, stake, wallet string }{
		{"below target with a separate wallet", "20000000", wallet2},
		{"at target with the machine key set as wallet", "40000000", address},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := arrivalChain{roleMin: "20000000", balance: "80000000", account: true, blockTime: arrivalAt, creator: owner}.start(t)
			writeStakeFixture(t, dir, "registered", c.stake)
			writeStakeFixture(t, dir, "payout", wallet2)
			writeStakeFixture(t, dir, "auto-stake.json", `{"mode":"target","target_udndr":40000000}`)
			var log bytes.Buffer
			r := arrivalRegistrar(&log, nil)
			r.StakeDir, r.Payout = dir, c.wallet
			r.alignWhenDue(Registry(r.Chain, r.ID))
			r.alignWhenDue(Registry(r.Chain, r.ID))
			if sends := txCalls(t, dir, "update-miner"); len(sends) != 0 || strings.Contains(log.String(), "update-miner") {
				t.Fatalf("unexpected payout change: %q\n%s", sends, &log)
			}
			want := fmt.Sprintf("the chain pays %s and records %s as the creator. This machine's key %s cannot add stake toward the automatic target of %s. The creator can add stake from their own key or choose the wallet the chain pays.",
				wallet2, owner, address, dndr(uint64(40000000)))
			if !strings.Contains(log.String(), want) {
				t.Fatalf("missing creator guidance: %s", &log)
			}
		})
	}
}

func TestAutoStakePayoutStaysPut(t *testing.T) {
	for _, c := range []struct {
		name, stake, payee, mode, flag string
	}{
		{"withdrawal pauses redirect", "20000000", wallet2, `{"mode":"target","target_udndr":40000000}`, "stake-withdrawal-unconfirmed"},
		{"minimum never redirects", "10000000", wallet2, `{"mode":"minimum"}`, ""},
		{"unreadable role keeps the payee", "10000000", address, `{"mode":"minimum"}`, "role-unread"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := arrivalChain{roleMin: "20000000", balance: "80000000", account: true, blockTime: arrivalAt}.start(t)
			writeStakeFixture(t, dir, "registered", c.stake)
			writeStakeFixture(t, dir, "payout", c.payee)
			writeStakeFixture(t, dir, "auto-stake.json", c.mode)
			if c.flag != "" {
				touchFile(t, dir, c.flag)
			}
			r := arrivalRegistrar(nil, nil)
			r.StakeDir = dir
			r.alignWhenDue(Registry(r.Chain, r.ID))
			if sends := txCalls(t, dir, "update-miner"); len(sends) != 0 {
				t.Fatalf("payout changed: %q", sends)
			}
		})
	}
}

func writeStakeFixture(t *testing.T, dir, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}
