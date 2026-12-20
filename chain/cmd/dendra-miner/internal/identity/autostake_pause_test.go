package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A settings file that said "off" and can no longer be read must not become "minimum": the pass stakes nothing and says
// the staking is paused (a read error other than "absent" is never a default).
func TestAutoStakeUnreadableOffNeverStakes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 file")
	}
	now := aheadEnd + aheadDay
	dir := t.TempDir()
	p := filepath.Join(dir, "auto-stake.json")
	if err := os.WriteFile(p, []byte(`{"mode":"off"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if got := ReadAutoStakePolicy(dir); got.Mode != AutoStakeUnreadable {
		t.Fatalf("an unreadable file reads as %+v", got)
	}
	state, added, _, _, _ := aheadPass(t, now, "0", "80000000", func(r *Registrar) { r.StakeDir = dir; r.AutoStake = true })
	if added != "" || state != TopUpPolicyUnread {
		t.Fatalf("operator chose off, settings unreadable: added %q udndr (%s)", added, state)
	}
	// Saving the settings again resumes the staking.
	if err := WriteAutoStakePolicy(dir, AutoStakePolicy{Mode: AutoStakeMinimum}); err != nil {
		t.Fatal(err)
	}
	if _, added, _, _, _ := aheadPass(t, now, "0", "80000000", func(r *Registrar) { r.StakeDir = dir; r.AutoStake = true }); added != "20000000" {
		t.Fatalf("after saving the settings again the pass added %q", added)
	}
}

// Only an absent file is the default: no directory, or no file in it.
func TestAutoStakeAbsentPolicyIsTheDefault(t *testing.T) {
	if p := ReadAutoStakePolicy(""); p.Mode != "" {
		t.Fatalf("no directory reads %+v", p)
	}
	if p := ReadAutoStakePolicy(t.TempDir()); p.Mode != "" {
		t.Fatalf("an absent file reads %+v", p)
	}
}

// The marker of an unconfirmed withdrawal is settled by the chain, by the hash it carries: a proof lifts it, nothing
// else does (no hash, a hash the chain does not return, a marker or a journal that cannot be read). Time never lifts it.
func TestAutoStakeMarkerSettledByHashOnly(t *testing.T) {
	now := aheadEnd + aheadDay
	hash := strings.Repeat("AB", 32) // the bench's `query tx` answers this hash, executed at height 41
	for _, c := range []struct {
		name       string
		marker     WithdrawalMarker
		raw        string // a marker written as is
		journal    string
		zeroHeight bool
		lifted     bool
	}{
		{name: "hash the chain returns", marker: WithdrawalMarker{Amount: 5000000, Tx: hash}, lifted: true},
		{name: "matching hash at height zero", marker: WithdrawalMarker{Amount: 5000000, Tx: hash}, zeroHeight: true},
		{name: "no hash", marker: WithdrawalMarker{Amount: 5000000}},
		{name: "hash the chain does not return", marker: WithdrawalMarker{Amount: 5000000, Tx: strings.Repeat("CD", 32)}},
		{name: "marker of an older kit", raw: ""},
		{name: "damaged marker", raw: "{"},
		{name: "journal that cannot be read", marker: WithdrawalMarker{Amount: 5000000, Tx: hash}, journal: "[{"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			if c.raw != "" || c.name == "marker of an older kit" || c.name == "damaged marker" {
				if err := os.WriteFile(filepath.Join(dir, "stake-withdrawal-unconfirmed"), []byte(c.raw), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := BeginStakeWithdrawal(dir, c.marker); err != nil {
				t.Fatal(err)
			}
			if c.journal != "" {
				if err := os.WriteFile(filepath.Join(dir, "stake-withdrawals.json"), []byte(c.journal), 0600); err != nil {
					t.Fatal(err)
				}
			}
			node := arrivalChain{required: "20000000", roleMin: "20000000", balance: "80000000", account: true, blockTime: now}.start(t)
			writeStakeFixture(t, node, "registered", "0")
			if c.zeroHeight {
				touchFile(t, node, "tx-height-zero")
			}
			r := arrivalRegistrar(nil, nil)
			r.StakeDir = dir
			state := r.TopUp()
			added := txCalls(t, node, "add-stake")
			if len(added) != 0 || state != TopUpPending {
				t.Fatalf("a pass with an unconfirmed withdrawal added %q (%s)", added, state)
			}
			_, exists, _ := ReadWithdrawalMarker(dir)
			if exists == c.lifted {
				t.Fatalf("marker exists = %v, want lifted = %v", exists, c.lifted)
			}
			if c.lifted {
				list, err := ReadStakeWithdrawals(dir)
				if err != nil || len(list) != 1 || list[0].Tx != hash || list[0].Amount != 5000000 || list[0].Height != 41 {
					t.Fatalf("the proven withdrawal is not in the journal: %+v %v", list, err)
				}
			} else if !StakeWithdrawalPending(dir, 1<<40) {
				t.Fatal("an unproven marker stopped pausing the staking")
			}
		})
	}
}

// The hash is added to the marker by replacement; a marker that cannot take it is left alone.
func TestAutoStakeMarkerTakesTheHash(t *testing.T) {
	dir := t.TempDir()
	hash := strings.Repeat("AB", 32)
	if err := RecordStakeWithdrawalTx(dir, hash); err == nil {
		t.Fatal("a hash was recorded with no marker")
	}
	if err := BeginStakeWithdrawal(dir, WithdrawalMarker{Amount: 7, Before: 9, BeforeRead: true, At: 3}); err != nil {
		t.Fatal(err)
	}
	if err := BeginStakeWithdrawal(dir, WithdrawalMarker{Amount: 7}); err == nil {
		t.Fatal("a second marker replaced the first")
	}
	if err := RecordStakeWithdrawalTx(dir, "not-a-hash"); err == nil {
		t.Fatal("a malformed hash was recorded")
	}
	if err := RecordStakeWithdrawalTx(dir, hash); err != nil {
		t.Fatal(err)
	}
	if m, exists, readable := ReadWithdrawalMarker(dir); !exists || !readable || m != (WithdrawalMarker{Amount: 7, Before: 9, BeforeRead: true, At: 3, Tx: hash}) {
		t.Fatalf("marker %+v exists=%v readable=%v", m, exists, readable)
	}
}
