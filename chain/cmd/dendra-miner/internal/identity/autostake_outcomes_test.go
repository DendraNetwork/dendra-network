package identity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

func TestAutoStakeRefusedAddClearsMarker(t *testing.T) {
	for _, tc := range []struct {
		name             string
		wantCallsPerPass int
		reason           string
	}{
		{"node refusal", 1, "insufficient funds"},
		{"local refusal", 0, "pays a fee"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recoveryChain(t)
			if tc.wantCallsPerPass == 0 {
				t.Setenv(chaincli.GasPriceEnv, "")
			} else {
				touchFile(t, dir, "add-refused")
			}
			stakeDir := t.TempDir()
			for pass := 1; pass <= 2; pass++ {
				var log strings.Builder
				r := arrivalRegistrar(&log, nil)
				r.StakeDir = stakeDir
				state := r.TopUp()
				sends := txCalls(t, dir, "add-stake")
				if state != TopUpRefused || len(sends) != pass*tc.wantCallsPerPass ||
					!strings.Contains(log.String(), "refused before inclusion") || !strings.Contains(log.String(), tc.reason) {
					t.Fatalf("pass %d: state %q, add-stake calls %q, log %q", pass, state, sends, &log)
				}
				checkAddShortfall(t, r)
				requireNoAddMarker(t, stakeDir)
			}
		})
	}
}

func TestAutoStakeMarkerWriteFailureSendsNothing(t *testing.T) {
	t.Run("directory at marker path", testAutoStakeBlockedMarker)
	t.Run("stake directory unavailable", func(t *testing.T) {
		dir := recoveryChain(t)
		touchFile(t, dir, "lost-add-answer")
		stakeDir := t.TempDir()
		writeStakeFixture(t, dir, "move-stake-dir", stakeDir)
		for pass := 1; pass <= 2; pass++ {
			r := arrivalRegistrar(nil, nil)
			r.StakeDir = stakeDir
			state := r.TopUp()
			// The account query succeeded, but the parent directory disappeared without creating a marker.
			requireNoAddMarker(t, stakeDir+"-away")
			if err := os.Rename(stakeDir+"-away", stakeDir); err != nil {
				t.Fatal(err)
			}
			if sends := txCalls(t, dir, "add-stake"); state != TopUpNotRead || len(sends) != 0 {
				t.Fatalf("pass %d: state %q, add-stake calls %q", pass, state, sends)
			}
		}
	})
}

func testAutoStakeBlockedMarker(t *testing.T) {
	dir := recoveryChain(t)
	var log strings.Builder
	r := arrivalRegistrar(&log, nil)
	r.StakeDir = t.TempDir()
	// The account query runs after the absence check. A directory at the destination prevents the save.
	marker := filepath.Join(r.StakeDir, topUpMarker)
	writeStakeFixture(t, dir, "block-add-marker", marker)
	state := r.TopUp()
	if sends := txCalls(t, dir, "add-stake"); state != TopUpNotRead || len(sends) != 0 ||
		!strings.Contains(log.String(), "could not prepare the add-stake") {
		t.Fatalf("state %q, add-stake calls %q, log %q", state, sends, &log)
	}
	if info, err := os.Stat(marker); err != nil || !info.IsDir() {
		t.Fatalf("the marker write was not blocked: %v", err)
	}
}

func TestAutoStakeUnreadableMarkerPauses(t *testing.T) {
	dir := recoveryChain(t)
	stakeDir := t.TempDir()
	marker := filepath.Join(stakeDir, topUpMarker)
	if err := os.Mkdir(marker, 0700); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	r := arrivalRegistrar(&log, nil)
	r.StakeDir = stakeDir
	if state, sends := r.TopUp(), txCalls(t, dir, "add-stake"); state != TopUpAddPending || len(sends) != 0 {
		t.Fatalf("state %q, add-stake calls %q", state, sends)
	}
	if info, err := os.Stat(marker); err != nil || !info.IsDir() {
		t.Fatalf("the unreadable marker was changed: %v", err)
	}
	for _, want := range []string{marker, "could not be read as a valid stake record", "move this file aside"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("pause message lacks %q: %s", want, &log)
		}
	}
}

func TestUnreadableStakeAddDoesNotBecomeALegacyMarker(t *testing.T) {
	dir := recoveryChain(t)
	stakeDir := t.TempDir()
	c := arrivalRegistrar(nil, nil).Chain
	for _, raw := range []string{`{"amount_udndr":5}`, "", "pending\n"} {
		writeStakeFixture(t, stakeDir, topUpMarker, raw)
		for _, height := range []string{"100000", "100001"} {
			writeStakeFixture(t, dir, "height", height)
			writeStakeFixture(t, dir, "sequence", height)
			if settledAt, pending := ResolveStakeAdd(c, stakeDir, address); settledAt != 0 || !pending {
				t.Errorf("marker %q at height %s resolved to (%d, %t)", raw, height, settledAt, pending)
			}
		}
		if got, err := os.ReadFile(filepath.Join(stakeDir, topUpMarker)); err != nil || string(got) != raw {
			t.Errorf("marker %q was changed to %q (%v)", raw, got, err)
		}
	}
}

func TestBeginStakeAddRefusesAnExistingMarker(t *testing.T) {
	recoveryChain(t)
	stakeDir := t.TempDir()
	const raw = `{"amount_udndr":5,"sequence_before":0,"timeout_height":60}`
	writeStakeFixture(t, stakeDir, topUpMarker, raw)
	c := arrivalRegistrar(nil, nil).Chain
	if a, err := BeginStakeAdd(c, stakeDir, address, 10); a != nil || err == nil {
		t.Errorf("begin add with a marker returned %+v (%v)", a, err)
	}
	if got, err := os.ReadFile(filepath.Join(stakeDir, topUpMarker)); err != nil || string(got) != raw {
		t.Errorf("existing marker changed to %q (%v)", got, err)
	}
}

func TestAutoStakeIncludedAddClearsMarker(t *testing.T) {
	for _, tc := range []struct{ name, code, want string }{
		{"executed", "0", TopUpStaked},
		{"failed", "5", TopUpRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recoveryChain(t)
			writeStakeFixture(t, dir, "tx-code", tc.code)
			if tc.want == TopUpRefused {
				touchFile(t, dir, "stale-stake")
			}
			var log strings.Builder
			r := arrivalRegistrar(&log, nil)
			r.StakeDir = t.TempDir()
			if state, sends := r.TopUp(), txCalls(t, dir, "add-stake"); state != tc.want || len(sends) != 1 {
				t.Fatalf("state %q, want %q; add-stake calls %q", state, tc.want, sends)
			}
			if tc.want == TopUpRefused && !strings.Contains(log.String(), "failed at height 41") {
				t.Fatalf("the inclusion failure was not reported: %s", &log)
			}
			requireNoAddMarker(t, r.StakeDir)
		})
	}
}

func TestAutoStakePendingInMemoryKeepsTheShortfallOnSend(t *testing.T) {
	dir := recoveryChain(t)
	touchFile(t, dir, "lost-add-answer")
	r := arrivalRegistrar(nil, nil)
	if state := r.TopUp(); state != TopUpAddPending {
		t.Fatalf("first pass = %q", state)
	}
	checkAddShortfall(t, r)
	if state, sends := r.TopUp(), txCalls(t, dir, "add-stake"); state != TopUpAddPending || len(sends) != 1 {
		t.Fatalf("second pass = %q, add-stake calls %q", state, sends)
	}
}

func TestAutoStakeCannotResumeUntilResolvedMarkerIsRemoved(t *testing.T) {
	dir := recoveryChain(t)
	stakeDir := t.TempDir()
	writeStakeFixture(t, stakeDir, topUpMarker, strings.Repeat("AB", 32))
	writeStakeFixture(t, dir, "block-add-removal", filepath.Join(stakeDir, topUpMarker))
	r := arrivalRegistrar(nil, nil)
	r.StakeDir = stakeDir
	state := r.TopUp()
	if _, err := os.Stat(filepath.Join(stakeDir, topUpMarker, "keep")); err != nil {
		t.Fatalf("the marker removal was not blocked: %v", err)
	}
	if sends := txCalls(t, dir, "add-stake"); state != TopUpAddPending || len(sends) != 0 {
		t.Fatalf("state %q, add-stake calls %q", state, sends)
	}
}

func TestStakeAddSaveReplacesTheMarker(t *testing.T) {
	dir, snapshot := t.TempDir(), t.TempDir()
	seq := uint64(0)
	a := StakeAddition{Amount: 20000000, Sequence: &seq, Expires: 60}
	if err := a.save(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, topUpMarker), filepath.Join(snapshot, topUpMarker)); err != nil {
		t.Fatal(err)
	}
	a.Tx = strings.Repeat("AB", 32)
	if err := a.save(dir); err != nil {
		t.Fatal(err)
	}
	if old, current := readStakeAdd(snapshot), readStakeAdd(dir); old == nil || old.unreadable != "" || old.Tx != "" ||
		current == nil || current.unreadable != "" || current.Tx != a.Tx {
		t.Fatalf("prior marker = %+v, current marker = %+v", old, current)
	}
}

func TestStakeTxRejectsCodeAboveUint32(t *testing.T) {
	dir := recoveryChain(t)
	hash := strings.Repeat("AB", 32)
	writeStakeFixture(t, dir, "tx-code", "4294967295")
	c := arrivalRegistrar(nil, nil).Chain
	if doc, height, code := readStakeTx(c, hash); doc == nil || height != 41 || code != 4294967295 {
		t.Fatalf("maximum code returned doc %v, height %d, code %d", doc, height, code)
	}
	writeStakeFixture(t, dir, "tx-code", "4294967296")
	if doc, height, code := readStakeTx(c, hash); doc != nil || height != 0 || code != 0 {
		t.Fatalf("out-of-range code returned doc %v, height %d, code %d", doc, height, code)
	}
}

func TestAutoStakeLeavesAnExistingPayeeBelowTarget(t *testing.T) {
	for _, tc := range []struct{ name, wallet, payout string }{
		{"third-party payee", wallet2, "dendra1otherxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"},
		{"creator already paid through the default", address, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := recoveryChain(t)
			writeStakeFixture(t, dir, "registered", "20000000")
			writeStakeFixture(t, dir, "payout", tc.payout)
			writeStakeFixture(t, dir, autoStakeFile, `{"mode":"target","target_udndr":40000000}`)
			r := arrivalRegistrar(nil, nil)
			r.StakeDir, r.Payout = dir, tc.wallet
			r.alignWhenDue(Registry(r.Chain, r.ID))
			if sends := txCalls(t, dir, "update-miner"); len(sends) != 0 {
				t.Fatalf("unexpected payout change: %q", sends)
			}
		})
	}
}

func TestPyIntShapes(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want int64
		ok   bool
	}{
		{nil, 0, true}, {"", 0, true}, {true, 1, true}, {false, 0, true},
		{" 5 ", 5, true}, {"1_000", 1000, true}, {json.Number("3000000000"), 3000000000, true}, {"-5", -5, true},
		{"0x10", 0, false}, {"1.5", 0, false}, {[]any{}, 0, false}, {map[string]any{}, 0, false}, {float64(3), 0, false},
	} {
		if got, ok := pyInt(tc.in); got != tc.want || ok != tc.ok {
			t.Errorf("pyInt(%T %v) = %d, %v; want %d, %v", tc.in, tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func checkAddShortfall(t *testing.T, r *Registrar) {
	t.Helper()
	if r.Shortfall == nil || r.Shortfall.Missing != 20000000 || r.Shortfall.OutOfDraws != OutNow {
		t.Fatalf("shortfall = %+v, want 20000000 missing and out of draws now", r.Shortfall)
	}
}

func requireNoAddMarker(t *testing.T, stakeDir string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(stakeDir, topUpMarker)); !os.IsNotExist(err) {
		t.Fatalf("the add marker should be absent: %v", err)
	}
}
