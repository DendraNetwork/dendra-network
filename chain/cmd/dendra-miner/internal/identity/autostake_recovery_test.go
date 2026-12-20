package identity

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
)

func TestAutoStakeResumesAfterAnExpiredAdd(t *testing.T) {
	for _, mode := range []string{"simulate-fail", "stale-stake"} {
		t.Run(mode, func(t *testing.T) {
			dir := recoveryChain(t)
			touchFile(t, dir, mode)
			touchFile(t, dir, "tx-missing")
			stakeDir := t.TempDir()
			var log bytes.Buffer
			pass := func() string {
				r := arrivalRegistrar(&log, nil)
				r.StakeDir = stakeDir
				return r.TopUp()
			}
			synctest.Test(t, func(t *testing.T) {
				if got := pass(); got != TopUpAddPending {
					t.Fatalf("first pass = %s: %s", got, &log)
				}
			})
			if mode == "simulate-fail" {
				if _, err := os.Stat(filepath.Join(dir, "added.log")); !os.IsNotExist(err) {
					t.Fatalf("the failed simulation should stop before broadcasting: %v", err)
				}
			}
			if !strings.Contains(log.String(), "dendra-miner stake clear-pause") {
				t.Errorf("the pause does not name its recovery command: %s", &log)
			}
			for _, name := range []string{mode, "tx-missing"} {
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "stale-stake" {
				touchFile(t, dir, "tx-missing")
			}
			writeStakeFixture(t, dir, "height", "60")
			if got := pass(); got != TopUpAddPending {
				t.Fatalf("the add can still land at its timeout height: got %s", got)
			}
			writeStakeFixture(t, dir, "height", "61")
			writeStakeFixture(t, dir, "sequence", "unreadable")
			if got := pass(); got != TopUpAddPending {
				t.Fatalf("an unreadable sequence settled the pause: got %s", got)
			}
			if mode == "stale-stake" {
				if err := os.Remove(filepath.Join(dir, "tx-missing")); err != nil {
					t.Fatal(err)
				}
				touchFile(t, dir, "query-old-tx-missing")
			}
			writeStakeFixture(t, dir, "sequence", "omitted")
			if got := pass(); got != TopUpStaked {
				t.Fatalf("expired add with unchanged sequence: got %s: %s", got, &log)
			}
			if !strings.Contains(calls(t, dir), "query auth account --output json --height 61") {
				t.Fatal("the sequence was not read at the committed height that proves expiry")
			}
		})
	}
}

func TestAutoStakeLetsTheFirstAddLandLate(t *testing.T) {
	dir := recoveryChain(t)
	touchFile(t, dir, "lost-add-answer")
	stakeDir := t.TempDir()
	pass := func() string {
		r := arrivalRegistrar(nil, nil)
		r.StakeDir = stakeDir
		return r.TopUp()
	}
	if got := pass(); got != TopUpAddPending {
		t.Fatalf("first pass = %s", got)
	}
	writeStakeFixture(t, dir, "height", "60")
	if got := pass(); got != TopUpAddPending || len(txCalls(t, dir, "add-stake")) != 1 {
		t.Fatalf("second pass = %s, add-stake calls: %q", got, txCalls(t, dir, "add-stake"))
	}
	writeStakeFixture(t, dir, "registered", "20000000")
	writeStakeFixture(t, dir, "registry-latest-stale", "0")
	writeStakeFixture(t, dir, "sequence", "1")
	writeStakeFixture(t, dir, "height", "61")
	if got := pass(); got != TopUpHeld || len(txCalls(t, dir, "add-stake")) != 1 {
		t.Fatalf("after late inclusion = %s, add-stake calls: %q", got, txCalls(t, dir, "add-stake"))
	}
}

func TestAutoStakeReadsStakeAtTheHashSettlementHeight(t *testing.T) {
	dir := recoveryChain(t)
	writeStakeFixture(t, dir, "registry-latest-stale", "0")
	stakeDir := t.TempDir()
	for pass, want := range []string{TopUpRefused, TopUpHeld} {
		r := arrivalRegistrar(nil, nil)
		r.StakeDir = stakeDir
		if got, sends := r.TopUp(), txCalls(t, dir, "add-stake"); got != want || len(sends) != 1 {
			t.Fatalf("pass %d: state %q, want %q; add-stake calls %q", pass+1, got, want, sends)
		}
	}
	if !strings.Contains(calls(t, dir), "query jobs get-miner --output json --height 41") {
		t.Fatal("the second pass did not read the registry at the block that included the add")
	}
}

func TestAutoStakeWaitsForTheSettledBlockAfterRestart(t *testing.T) {
	dir := recoveryChain(t)
	stakeDir := t.TempDir()
	writeStakeFixture(t, dir, "registry-latest-stale", "0")
	pass := func(want string, count int) {
		t.Helper()
		r := arrivalRegistrar(nil, nil)
		r.StakeDir = stakeDir
		if got, sends := r.TopUp(), txCalls(t, dir, "add-stake"); got != want || len(sends) != count {
			t.Fatalf("state %q, want %q; cumulative sends %d, want %d", got, want, len(sends), count)
		}
	}
	pass(TopUpRefused, 1)
	if !StakeAddPending(stakeDir) {
		t.Fatal("the unconfirmed registry read cleared the marker")
	}
	pass(TopUpHeld, 1)
	requireNoAddMarker(t, stakeDir)

	// A different node only has block 40. Even a pinned read there would show the old stake.
	writeStakeFixture(t, dir, "registry-at", "40")
	writeStakeFixture(t, dir, "registered", "0")
	pass(TopUpNotRead, 1)
	writeStakeFixture(t, dir, "height", "41")
	writeStakeFixture(t, dir, "registry-at", "41")
	writeStakeFixture(t, dir, "registered", "20000000")
	pass(TopUpHeld, 1)

	// A later block has a new shortfall. The node has pruned the settlement block.
	writeStakeFixture(t, dir, "height", "52")
	writeStakeFixture(t, dir, "registry-at", "52")
	writeStakeFixture(t, dir, "registered", "19000000")
	if err := os.Remove(filepath.Join(dir, "registry-latest-stale")); err != nil {
		t.Fatal(err)
	}
	pass(TopUpStaked, 2)
	if !strings.Contains(calls(t, dir), "query jobs get-miner --output json --height 52") ||
		!strings.HasSuffix(txCalls(t, dir, "add-stake")[1], " 1000000") {
		t.Fatal("the new add should cover only the shortfall at block 52")
	}
}

func TestAutoStakeKeepsTheFloorAfterImmediateConfirmation(t *testing.T) {
	for _, storage := range []string{"disk", "memory"} {
		t.Run(storage, func(t *testing.T) {
			dir := recoveryChain(t)
			r := arrivalRegistrar(nil, nil)
			if storage == "disk" {
				r.StakeDir = t.TempDir()
			}
			if got := r.TopUp(); got != TopUpStaked {
				t.Fatalf("first pass = %s", got)
			}
			if storage == "disk" {
				requireNoAddMarker(t, r.StakeDir)
			}
			writeStakeFixture(t, dir, "registry-latest-stale", "0")
			writeStakeFixture(t, dir, "height", "41")
			if got := r.TopUp(); got != TopUpHeld || len(txCalls(t, dir, "add-stake")) != 1 {
				t.Fatalf("stale latest after confirmation: state %s, calls %q", got, txCalls(t, dir, "add-stake"))
			}
		})
	}
}

func TestAutoStakeUnreadableFloorKeepsTheMarker(t *testing.T) {
	dir := recoveryChain(t)
	r := arrivalRegistrar(nil, nil)
	r.StakeDir = t.TempDir()
	writeStakeFixture(t, r.StakeDir, topUpMarker, strings.Repeat("AB", 32))
	writeStakeFixture(t, r.StakeDir, "stake-add-height", "broken")
	if got := r.TopUp(); got != TopUpAddPending || !StakeAddPending(r.StakeDir) {
		t.Fatalf("settlement with an unreadable floor = %s, pending %t", got, StakeAddPending(r.StakeDir))
	}
	if err := os.Remove(filepath.Join(r.StakeDir, topUpMarker)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"broken", "0", "9223372036854775808", ""} {
		writeStakeFixture(t, r.StakeDir, "stake-add-height", raw)
		if got := r.TopUp(); got != TopUpNotRead || len(txCalls(t, dir, "add-stake")) != 0 {
			t.Fatalf("floor %q: state %s, calls %q", raw, got, txCalls(t, dir, "add-stake"))
		}
	}
}

func TestOlderHashCannotLowerTheExpiryFloor(t *testing.T) {
	dir := recoveryChain(t)
	stakeDir := t.TempDir()
	r := arrivalRegistrar(nil, nil)
	r.StakeDir = stakeDir
	writeStakeFixture(t, stakeDir, topUpMarker, `{"amount_udndr":10,"sequence_before":4,"timeout_height":60}`)
	writeStakeFixture(t, dir, "height", "61")
	writeStakeFixture(t, dir, "sequence", "3")
	if h, pending := ResolveStakeAdd(r.Chain, stakeDir, r.Addr); !pending || h != 0 {
		t.Fatalf("a lower sequence settled the marker at %d", h)
	}
	writeStakeFixture(t, dir, "sequence", "4")
	if h, pending := ResolveStakeAdd(r.Chain, stakeDir, r.Addr); pending || h != 61 {
		t.Fatalf("expiry settlement = (%d, %t)", h, pending)
	}
	writeStakeFixture(t, stakeDir, topUpMarker, strings.Repeat("AB", 32))
	writeStakeFixture(t, dir, "height", "41")
	writeStakeFixture(t, dir, "registry-at", "41")
	if h, pending := ResolveStakeAdd(r.Chain, stakeDir, r.Addr); pending || h != 41 {
		t.Fatalf("hash settlement = (%d, %t)", h, pending)
	}
	if got := r.TopUp(); got != TopUpNotRead || len(txCalls(t, dir, "add-stake")) != 0 {
		t.Fatalf("an older inclusion replaced the expiry floor: state %s, calls %q", got, txCalls(t, dir, "add-stake"))
	}
	requireNoAddMarker(t, stakeDir)
}

func TestAutoStakeSettlesOldAddWhenItsSequenceIsConsumed(t *testing.T) {
	for _, tc := range []struct{ name, marker string }{
		{"without hash", "pending"},
		{"unknown hash", strings.Repeat("AB", 32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recoveryChain(t)
			stakeDir := t.TempDir()
			writeStakeFixture(t, stakeDir, topUpMarker, tc.marker)
			touchFile(t, dir, "tx-missing")
			touchFile(t, dir, "lost-add-answer")
			pass := func() string {
				r := arrivalRegistrar(nil, nil)
				r.StakeDir = stakeDir
				return r.TopUp()
			}
			if got := pass(); got != TopUpAddPending {
				t.Fatalf("old marker on first read = %s", got)
			}
			writeStakeFixture(t, dir, "height", "70")
			if got := pass(); got != TopUpAddPending || len(txCalls(t, dir, "add-stake")) != 0 {
				t.Fatalf("time alone settled an old add: %s", got)
			}
			writeStakeFixture(t, dir, "sequence", "1")
			writeStakeFixture(t, dir, "height", "71")
			writeStakeFixture(t, dir, "registered", "20000000")
			touchFile(t, dir, "catching-up")
			if got := pass(); got != TopUpAddPending {
				t.Fatalf("a node still catching up settled the old add: %s", got)
			}
			if err := os.Remove(filepath.Join(dir, "catching-up")); err != nil {
				t.Fatal(err)
			}
			if got := pass(); got != TopUpHeld || len(txCalls(t, dir, "add-stake")) != 0 {
				t.Fatalf("old add with its sequence consumed = %s, calls %q", got, txCalls(t, dir, "add-stake"))
			}
			if _, err := os.Stat(filepath.Join(stakeDir, topUpMarker)); !os.IsNotExist(err) {
				t.Fatalf("settled marker still present: %v", err)
			}
		})
	}
}

func TestAutoStakeCachedAddKeepsHash(t *testing.T) {
	dir := recoveryChain(t)
	touchFile(t, dir, "add-cached")
	stakeDir := t.TempDir()
	r := arrivalRegistrar(nil, nil)
	r.StakeDir = stakeDir
	got := r.TopUp()
	raw, err := os.ReadFile(filepath.Join(stakeDir, "stake-topup-unconfirmed"))
	if got != TopUpAddPending || err != nil || !strings.Contains(string(raw), strings.Repeat("AB", 32)) || len(txCalls(t, dir, "add-stake")) != 1 {
		t.Fatalf("cached add = %s, marker %q (%v), calls %q", got, raw, err, txCalls(t, dir, "add-stake"))
	}
}

func TestAutoStakeRetriesTheOriginalAmount(t *testing.T) {
	dir := recoveryChain(t)
	touchFile(t, dir, "sequence-mismatch")
	r := arrivalRegistrar(nil, nil)
	r.StakeDir = t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		if got := r.TopUp(); got != TopUpStaked {
			t.Fatalf("retry = %s", got)
		}
	})
	raw, err := os.ReadFile(filepath.Join(dir, "added.log"))
	if err != nil || !reflect.DeepEqual(strings.Fields(string(raw)), []string{"20000000", "20000000"}) {
		t.Fatalf("sent amounts = %q (%v)", raw, err)
	}
	for _, call := range txCalls(t, dir, "add-stake") {
		if !strings.Contains(call, "--timeout-height 60") {
			t.Fatalf("retry did not keep the original attempt's expiry: %s", call)
		}
	}
}

func TestAutoStakeLogsNonCreatorOnChange(t *testing.T) {
	var log bytes.Buffer
	r := arrivalRegistrar(&log, nil)
	r.Payout = ""
	policy := AutoStakePolicy{Mode: AutoStakeTarget, Target: 40000000}
	rec := Registration{State: RegistryPresent, Creator: wallet2}
	line := "records " + wallet2 + " as the creator"
	for i := 0; i < 3; i++ {
		r.alignStakePayout(rec, policy)
	}
	if got := strings.Count(log.String(), line); got != 1 {
		t.Errorf("repeated readings logged the non-creator %d times", got)
	}
	mine := Registration{State: RegistryPresent, Creator: r.Addr}
	r.alignStakePayout(mine, policy)
	r.alignStakePayout(rec, policy)
	if got := strings.Count(log.String(), line); got != 2 {
		t.Errorf("leaving and returning to non-creator logged the line %d times", got)
	}
	policy.Target++
	r.alignStakePayout(rec, policy)
	if got := strings.Count(log.String(), line); got != 3 {
		t.Errorf("changing the target logged the line %d times", got)
	}
}

func recoveryChain(t *testing.T) string {
	t.Helper()
	dir := arrivalChain{required: "20000000", roleMin: "20000000", balance: "80000000", account: true, blockTime: aheadEnd + aheadDay}.start(t)
	writeStakeFixture(t, dir, "registered", "0")
	return dir
}

func TestAutoStakeExplainsTheSettlementFloor(t *testing.T) {
	dir := recoveryChain(t)
	var log bytes.Buffer
	r := arrivalRegistrar(&log, nil)
	r.StakeDir = t.TempDir()
	floor := filepath.Join(r.StakeDir, stakeFloorFile)
	writeStakeFixture(t, r.StakeDir, stakeFloorFile, "broken")
	check := func(state string, words ...string) {
		t.Helper()
		log.Reset()
		if got := r.TopUp(); got != state || len(txCalls(t, dir, "add-stake")) != 0 {
			t.Fatalf("state %q, sends %v", got, txCalls(t, dir, "add-stake"))
		}
		for _, word := range words {
			if !strings.Contains(log.String(), word) {
				t.Errorf("missing %q in %q", word, &log)
			}
		}
	}
	check(TopUpNotRead, floor, `"broken"`, "positive block height", "restore")
	writeStakeFixture(t, r.StakeDir, topUpMarker, strings.Repeat("AB", 32))
	check(TopUpAddPending, floor, `"broken"`, "keep", topUpMarker)
	if !StakeAddPending(r.StakeDir) {
		t.Fatal("the corrupt floor must leave the landed marker in place")
	}
	if err := os.Rename(floor, floor+".saved"); err != nil {
		t.Fatal(err)
	}
	writeStakeFixture(t, dir, "registered", "20000000")
	check(TopUpHeld)
	if raw, err := os.ReadFile(floor); err != nil || string(raw) != "41" || StakeAddPending(r.StakeDir) {
		t.Fatalf("recovery left floor %q (%v), pending %t", raw, err, StakeAddPending(r.StakeDir))
	}
	writeStakeFixture(t, dir, "registry-at", "40")
	writeStakeFixture(t, r.StakeDir, stakeFloorFile, "1000")
	check(TopUpNotRead, floor, "1000", "40", "wait")
	touchFile(t, dir, "catching-up")
	check(TopUpNotRead, floor, "1000", "40", "sync")
}

func TestAutoStakePinsTheReadWithoutSettlementFiles(t *testing.T) {
	dir := recoveryChain(t)
	r := arrivalRegistrar(nil, nil)
	r.StakeDir = t.TempDir()
	writeStakeFixture(t, dir, "registered", "20000000")
	writeStakeFixture(t, dir, "registry-latest-stale", "0")
	writeStakeFixture(t, r.StakeDir, topUpMarker, "broken")
	writeStakeFixture(t, r.StakeDir, stakeFloorFile, "broken")
	marker := filepath.Join(r.StakeDir, topUpMarker)
	if err := os.Rename(marker, marker+".saved"); err != nil {
		t.Fatal(err)
	}
	if got := r.TopUp(); got != TopUpNotRead || len(txCalls(t, dir, "add-stake")) != 0 {
		t.Fatalf("the damaged floor alone should block the add: %s", got)
	}
	if err := os.Remove(filepath.Join(r.StakeDir, stakeFloorFile)); err != nil {
		t.Fatal(err)
	}
	if got := r.TopUp(); got != TopUpHeld || len(txCalls(t, dir, "add-stake")) != 0 ||
		!strings.Contains(calls(t, dir), "query jobs get-miner --output json --height 40") {
		t.Fatalf("stale latest: state %s, sends %q", got, txCalls(t, dir, "add-stake"))
	}
	writeStakeFixture(t, dir, "height", "0")
	if got := r.TopUp(); got != TopUpNotRead || len(txCalls(t, dir, "add-stake")) != 0 {
		t.Fatalf("missing height: state %s, sends %q", got, txCalls(t, dir, "add-stake"))
	}
}

func TestAutoStakeExplainsCatchUpWithoutAFloor(t *testing.T) {
	dir := recoveryChain(t)
	touchFile(t, dir, "catching-up")
	var log bytes.Buffer
	r := arrivalRegistrar(&log, nil)
	r.StakeDir = t.TempDir()
	if got := r.TopUp(); got != TopUpNotRead || len(txCalls(t, dir, "add-stake")) != 0 {
		t.Fatalf("catching up: state %s, sends %q", got, txCalls(t, dir, "add-stake"))
	}
	for _, want := range []string{"latest_block_height=40", "catching_up=true", "catching_up=false", "Wait for the node to finish syncing"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("missing %q in %q", want, &log)
		}
	}
}

func TestStakeAddFloorAcceptsOneTrailingNewline(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		raw  string
		want uint64
	}{
		{"91", 91},
		{"91\n", 91},
		{"91\n\n", 0},
		{" 91\n", 0},
		{"91 \n", 0},
		{"0\n", 0},
		{"9223372036854775808\n", 0},
	} {
		writeStakeFixture(t, dir, stakeFloorFile, tc.raw)
		got, err := stakeAddFloor(dir)
		if got != tc.want || (err == nil) != (tc.want > 0) {
			t.Errorf("floor %q = %d (%v), want %d", tc.raw, got, err, tc.want)
		}
	}
}

func TestStakeAddFloorRefusesNonRegularFiles(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			floor := filepath.Join(dir, stakeFloorFile)
			if kind == "directory" {
				if err := os.Mkdir(floor, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				writeStakeFixture(t, dir, "other-floor", "91")
				if err := os.Symlink("other-floor", floor); err != nil {
					t.Fatal(err)
				}
			}
			if height, err := stakeAddFloor(dir); height != 0 || err == nil ||
				!strings.Contains(err.Error(), "instead of a regular file") {
				t.Fatalf("%s floor = %d (%v)", kind, height, err)
			}
		})
	}
}
