package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/config"
)

func TestStakeAddUnknownPausesUntilChainProof(t *testing.T) {
	for _, mode := range []string{"txfail", "txcached", "refuse"} {
		t.Run(mode, func(t *testing.T) {
			n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
			s := &config.Settings{Network: "bench"}
			dir := t.TempDir()
			c := n.chain()
			put := func(name, value string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(n.dir, name), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			put(mode, "")
			put("txmissing", "")
			var out bytes.Buffer
			stakeSend(c, stakeMachine, s, dir, "add", 10000000, true, &out)
			if r := replyOf(t, &out); !r.Unknown {
				t.Fatalf("the add outcome should be unknown: %+v", r)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "stake-topup-unconfirmed"))
			if err != nil || (mode == "txcached" && !strings.Contains(string(raw), stakeHash)) {
				t.Errorf("manual add marker = %q (%v)", raw, err)
			}
			read := func() stakeDoc {
				t.Helper()
				out.Reset()
				stakeRead(c, stakeMachine, s, dir, &out)
				var d stakeDoc
				if err := json.Unmarshal(out.Bytes(), &d); err != nil {
					t.Fatal(err)
				}
				return d
			}
			if d := read(); !d.AutoStakePaused || !d.StakeAddPending {
				t.Error("stake read hid the unconfirmed add")
			}
			out.Reset()
			if rc := stakeSend(c, stakeMachine, s, dir, "add", 10000000, true, &out); rc != exitRefused || strings.Count(n.log(), "add-stake") != 1 {
				t.Errorf("a second manual add was not blocked: %s (%d), calls %q", &out, rc, n.log())
			}
			if r := replyOf(t, &out); r.Plan != "" || !strings.Contains(r.Why, "dendra-miner stake clear-pause") {
				t.Errorf("the pending add should be refused before planning a new one: %+v", r)
			}
			put("height", "110")
			out.Reset()
			stakeClearPause(c, stakeMachine, s, dir, true, &out)
			if r := replyOf(t, &out); r.OK || !strings.Contains(r.Why, "add-stake") || !read().AutoStakePaused {
				t.Errorf("clear-pause --yes bypassed or hid an unproven add: %+v", r)
			}
			if mode == "txcached" {
				if err := os.Remove(filepath.Join(n.dir, "txmissing")); err != nil {
					t.Fatal(err)
				}
			} else {
				put("height", "111")
				put("seq-unread", "")
				out.Reset()
				stakeClearPause(c, stakeMachine, s, dir, false, &out)
				if r := replyOf(t, &out); r.OK || !read().AutoStakePaused {
					t.Errorf("clear-pause accepted an unreadable sequence: %+v", r)
				}
				if err := os.Remove(filepath.Join(n.dir, "seq-unread")); err != nil {
					t.Fatal(err)
				}
			}
			out.Reset()
			stakeClearPause(c, stakeMachine, s, dir, false, &out)
			if r := replyOf(t, &out); !r.OK || !strings.Contains(r.Result, "add-stake") || read().AutoStakePaused {
				t.Errorf("the chain settled the add, but clear-pause did not clear it: %+v", r)
			}
		})
	}
}

func TestStakeClearPauseExplainsUnreadableAddMarkers(t *testing.T) {
	n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
	s := &config.Settings{Network: "bench"}
	dir := t.TempDir()
	marker := filepath.Join(dir, "stake-topup-unconfirmed")
	for _, raw := range []string{`{"amount_udndr":5}`, "", "pending\n"} {
		if err := os.WriteFile(marker, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		for _, op := range []string{"add", "clear-pause", "clear-pause --yes"} {
			var out bytes.Buffer
			var rc int
			if op == "add" {
				rc = stakeSend(n.chain(), stakeMachine, s, dir, "add", 10000000, true, &out)
			} else {
				rc = stakeClearPause(n.chain(), stakeMachine, s, dir, op == "clear-pause --yes", &out)
			}
			r := replyOf(t, &out)
			if rc != exitRefused || r.OK || r.Sent {
				t.Errorf("marker %q, %s: exit %d, reply %+v", raw, op, rc, r)
			}
			for _, want := range []string{marker, "could not be read as a valid stake record", "A readable record is needed", "Stop the miner", "confirmed on chain", "20 blocks", "legacy", "record the proof height in " + filepath.Join(dir, "stake-add-height") + " first", "Only then move this file aside"} {
				if !strings.Contains(r.Why, want) {
					t.Errorf("marker %q, %s: refusal lacks %q: %s", raw, op, want, r.Why)
				}
			}
		}
		if got, err := os.ReadFile(marker); err != nil || string(got) != raw || n.log() != "" {
			t.Errorf("marker %q is now %q (%v), calls %q", raw, got, err, n.log())
		}
		// Record the proof height before moving an unreadable marker aside.
		if err := os.WriteFile(filepath.Join(dir, "stake-add-height"), []byte("90"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(marker, marker+".saved"); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		rc := stakeClearPause(n.chain(), stakeMachine, s, dir, false, &out)
		if r := replyOf(t, &out); rc != exitStopped || !r.OK || r.Sent {
			t.Errorf("after moving the marker aside: exit %d, reply %+v", rc, r)
		}
	}
}

func TestConfirmedManualAddGuardsTheNextStakeReading(t *testing.T) {
	n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
	s := &config.Settings{Network: "bench"}
	dir := t.TempDir()
	var out bytes.Buffer
	send := func() stakeReply {
		out.Reset()
		stakeSend(n.chain(), stakeMachine, s, dir, "add", 10000000, true, &out)
		return replyOf(t, &out)
	}
	if r := send(); !r.Sent || !r.OK {
		t.Fatalf("first add = %+v", r)
	}
	// The node still answers unpinned reads, but cannot serve the confirmed block.
	if err := os.WriteFile(filepath.Join(n.dir, "pinned-unread"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if r := send(); r.OK || r.Plan != "" || strings.Count(n.log(), "add-stake") != 1 {
		t.Fatalf("manual add after settlement: reply %+v, calls %q", r, n.log())
	}
}

func TestStakeFloorRecoveryInstructions(t *testing.T) {
	n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
	s := &config.Settings{Network: "bench"}
	dir := t.TempDir()
	floor := filepath.Join(dir, "stake-add-height")
	// The node reports block 90 and cannot serve the future settlement block.
	if err := os.WriteFile(filepath.Join(n.dir, "pinned-unread"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"broken", []string{`"broken"`, "positive block height", "restore"}},
		{"1000", []string{"1000", "90", "wait"}},
	} {
		if err := os.WriteFile(floor, []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		var read bytes.Buffer
		stakeRead(n.chain(), stakeMachine, s, dir, &read)
		var d struct {
			AutoStakePaused bool   `json:"auto_stake_paused"`
			CanSign         bool   `json:"can_sign"`
			StakeReadError  string `json:"stake_read_error"`
		}
		if err := json.Unmarshal(read.Bytes(), &d); err != nil {
			t.Fatal(err)
		}
		if !d.AutoStakePaused || !strings.Contains(d.StakeReadError, floor) || d.CanSign {
			t.Errorf("floor %q: paused %t, can sign %t, error %q", tc.raw, d.AutoStakePaused, d.CanSign, d.StakeReadError)
		}
		if tc.raw == "broken" && !strings.Contains(d.StakeReadError, "no earlier add can still land") {
			t.Errorf("a missing marker needs a chain check before restoring the floor: %s", d.StakeReadError)
		}
		for _, op := range []string{"add", "withdraw", "clear-pause", "clear-pause --yes"} {
			var out bytes.Buffer
			var rc int
			if strings.HasPrefix(op, "clear-pause") {
				rc = stakeClearPause(n.chain(), stakeMachine, s, dir, op == "clear-pause --yes", &out)
			} else {
				rc = stakeSend(n.chain(), stakeMachine, s, dir, op, 1000000, true, &out)
			}
			r := replyOf(t, &out)
			if rc == exitStopped || r.Sent || r.OK || n.log() != "" {
				t.Fatalf("%s, floor %s: exit %d, reply %+v, sends %q", op, tc.raw, rc, r, n.log())
			}
			for _, word := range append([]string{floor}, tc.want...) {
				if !strings.Contains(r.Why, word) {
					t.Errorf("%s: missing %q in %q", op, word, r.Why)
				}
			}
		}
	}
}

func TestStakeClearPauseRebuildsTheFloorOnlyWithAMarker(t *testing.T) {
	for _, withMarker := range []bool{false, true} {
		name := "without marker"
		if withMarker {
			name = "with marker"
		}
		t.Run(name, func(t *testing.T) {
			n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
			s := &config.Settings{Network: "bench"}
			dir := t.TempDir()
			floor := filepath.Join(dir, "stake-add-height")
			marker := filepath.Join(dir, "stake-topup-unconfirmed")
			if err := os.WriteFile(floor, []byte("damaged"), 0600); err != nil {
				t.Fatal(err)
			}
			if withMarker {
				if err := os.WriteFile(marker, []byte(stakeHash), 0600); err != nil {
					t.Fatal(err)
				}
			}
			clear := func() (int, stakeReply) {
				t.Helper()
				var out bytes.Buffer
				rc := stakeClearPause(n.chain(), stakeMachine, s, dir, true, &out)
				return rc, replyOf(t, &out)
			}
			rc, r := clear()
			if rc != exitRefused || r.OK || !strings.Contains(r.Why, `"damaged"`) {
				t.Fatalf("damaged floor: exit %d, reply %+v", rc, r)
			}
			if withMarker {
				if !strings.Contains(r.Why, "keep "+filepath.Base(marker)) || !strings.Contains(r.Why, "move only the damaged floor aside") {
					t.Errorf("missing marker recovery instructions: %s", r.Why)
				}
			} else if !strings.Contains(r.Why, "No add-stake marker was found") ||
				!strings.Contains(r.Why, "clear-pause cannot rebuild") ||
				!strings.Contains(r.Why, "no earlier add can still land") ||
				strings.Contains(r.Why, "move only the damaged floor aside") {
				t.Errorf("wrong recovery instructions without a marker: %s", r.Why)
			}
			if err := os.Rename(floor, floor+".saved"); err != nil {
				t.Fatal(err)
			}
			rc, r = clear()
			raw, err := os.ReadFile(floor)
			if withMarker {
				if rc != exitStopped || !r.OK || err != nil || string(raw) != "91" {
					t.Errorf("marker recovery: exit %d, reply %+v, floor %q (%v)", rc, r, raw, err)
				}
				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Errorf("settled marker is still present: %v", err)
				}
			} else if rc != exitRefused || r.OK || !os.IsNotExist(err) ||
				!strings.Contains(r.Why, floor) || !strings.Contains(r.Why, "clear-pause cannot rebuild") ||
				!strings.Contains(r.Why, "synchronized height") {
				t.Errorf("missing floor and marker: exit %d, reply %+v, floor %q (%v)", rc, r, raw, err)
			}
			if n.log() != "" {
				t.Fatalf("clear-pause sent a transaction: %s", n.log())
			}
		})
	}
}

func TestStakeFloorAboveTipOffersCorrections(t *testing.T) {
	n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
	s := &config.Settings{Network: "bench"}
	dir := t.TempDir()
	floor := filepath.Join(dir, "stake-add-height")
	for path, raw := range map[string]string{floor: "9000", filepath.Join(n.dir, "pinned-unread"): ""} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	rc := stakeSend(n.chain(), stakeMachine, s, dir, "add", 1000000, true, &out)
	r := replyOf(t, &out)
	if rc != exitUnproven || r.OK || r.Sent || n.log() != "" {
		t.Fatalf("future floor: exit %d, reply %+v, sends %q", rc, r, n.log())
	}
	for _, want := range []string{floor, "records block 9000", "reports block 90", "wait for a synchronized node",
		"another chain", "dendra-bench", "mistyped", "restore it to a verified height", "no earlier add can still land"} {
		if !strings.Contains(r.Why, want) {
			t.Errorf("missing %q in %q", want, r.Why)
		}
	}
}

func TestStakeClearPauseShowsUnreadableMarkerValue(t *testing.T) {
	n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
	s := &config.Settings{Network: "bench"}
	for _, tc := range []struct{ name, raw, want string }{
		{"empty", "", `read ""`},
		{"invalid", "invalid\nrecord", `read "invalid\nrecord"`},
		{"long", strings.Repeat("x", 64) + "beyond preview", "(78 bytes)"},
		{"directory", "", "is a directory"},
		{"symlink", "other marker contents", "instead of a regular file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "stake-topup-unconfirmed")
			switch tc.name {
			case "directory":
				if err := os.Mkdir(marker, 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(dir, "other")
				if err := os.WriteFile(target, []byte(tc.raw), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, marker); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(marker, []byte(tc.raw), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			rc := stakeClearPause(n.chain(), stakeMachine, s, dir, true, &out)
			r := replyOf(t, &out)
			if rc != exitRefused || r.OK || !strings.Contains(r.Why, tc.want) ||
				strings.Contains(r.Why, "beyond preview") || strings.Contains(r.Why, "other marker contents") ||
				n.log() != "" {
				t.Fatalf("exit %d, reply %+v, sends %q", rc, r, n.log())
			}
		})
	}
}

func TestStakeClearPauseShowsPendingAddHeights(t *testing.T) {
	n := newFakeStakeNode(t, stakeMachine, 500000000, 100000000)
	s := &config.Settings{Network: "bench"}
	for _, tc := range []struct{ name, raw, want string }{
		{"signed", `{"amount_udndr":5,"sequence_before":4,"timeout_height":110}`, "signed timeout height is 110"},
		{"legacy", `{"sequence_before":4,"legacy_observed_height":85}`, "legacy sequence was observed at block 85"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "stake-topup-unconfirmed")
			if err := os.WriteFile(marker, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			rc := stakeClearPause(n.chain(), stakeMachine, s, dir, true, &out)
			r := replyOf(t, &out)
			if rc != exitRefused || r.OK || !strings.Contains(r.Why, tc.want) ||
				!strings.Contains(r.Why, "node reports block 90") ||
				!strings.Contains(r.Why, "dendra-miner stake clear-pause") || n.log() != "" {
				t.Fatalf("exit %d, reply %+v, sends %q", rc, r, n.log())
			}
		})
	}
}
