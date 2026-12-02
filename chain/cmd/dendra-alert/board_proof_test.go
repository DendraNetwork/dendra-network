package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Before its first build, and after failed builds with nothing kept, the proof feed serves its refresh
// section alone (the_proof.py::new_cache and publish): the board shows "?" and stores null, never zeros.
// While it serves a snapshot it kept, the figures show as stale and the summary does not compare them.
func TestBoardProofNotBuiltOrStale(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.capacity = func() (int, string) { return 200, capacityJSON }
	f.status = func() (int, string) { return 200, programmeJSON }
	f.setConfig(map[string]string{setAccepted: "0,1,6"})
	b := f.enableBoard()
	var out bytes.Buffer
	f.app.out = &out
	failed := `{"refresh":{"current":false,"attempted_at":1792821540,"failing_since":1792821300,"reason":"refresh failed (TimeoutError)","snapshot_generated_at":null,"build_s":20.1,"gap_s":null,"slow_build":null}}`
	height := 1000
	for _, body := range []string{notBuiltProof, failed} {
		body := body
		f.proof = func() (int, string) { return 200, body }
		height += 60
		if c := f.pass(height); c != 0 {
			t.Fatalf("a proof feed with no snapshot is not a failed pass: exit %d", c)
		}
		e := b.lastLive()
		for _, name := range []string{"Jobs", "Audits", "Held", "Slashes"} {
			if got := fieldValue(t, e, name); got != "?" {
				t.Errorf("%s from a feed with no snapshot: %q", name, got)
			}
		}
		if e.Description != "No alert firing.\nUnreadable: proof" || e.Color != colorUnreadable {
			t.Errorf("a feed with no snapshot must be named and amber: %q %x", e.Description, e.Color)
		}
		f.advance(5 * time.Minute)
	}
	contains(t, "run log", out.String(), "board: proof: cannot read: the proof feed has built no snapshot yet")
	// The first summary fell in that window: it compares nothing and stores null, never 0.
	s := b.summaries()
	if len(s) != 1 || fieldValue(t, s[0], "Jobs settled") != "? (?)" || fieldValue(t, s[0], "Audits opened") != "? (?)" {
		t.Fatalf("a summary with no proof snapshot: %+v", s)
	}
	raw, _ := os.ReadFile(statePath(f.dir))
	for _, key := range []string{`"jobs_settled": null`, `"audits_opened": null`, `"audits_concluded": null`} {
		contains(t, "state.json", string(raw), key)
	}

	// The feed serves the snapshot it kept: its figures show, marked stale and dated, and amber.
	stale := strings.Replace(proofJSON, freshRefresh, staleRefresh, 1)
	f.proof = func() (int, string) { return 200, stale }
	height += 60
	if c := f.pass(height); c != 0 {
		t.Fatalf("a stale proof feed is not a failed pass: exit %d", c)
	}
	e := b.lastLive()
	for name, want := range map[string]string{
		"Jobs": "17,083 total, 16,378 settled (stale)", "Audits": "3,304 opened, 65 by a jury, 156 in progress (stale)",
		"Held": "156 jobs, 1.04 DNDR (stale)", "Slashes": "4 (stale)",
	} {
		if got := fieldValue(t, e, name); got != want {
			t.Errorf("%s from a stale feed: want %q, got %q", name, want, got)
		}
	}
	wantStale := "Stale: proof, figures of 2026-10-24 05:40 UTC, its refresh failing since 2026-10-24 05:45 UTC"
	if e.Description != "No alert firing.\n"+wantStale || e.Color != colorUnreadable {
		t.Errorf("a stale feed must be named and amber: %q %x", e.Description, e.Color)
	}
	contains(t, "run log", out.String(), "board: stale: proof, figures of 2026-10-24 05:40 UTC")
	// The next summary does not compare kept figures: it would date their change to the wrong day.
	f.clock = time.Date(2026, 10, 25, 6, 0, 0, 0, time.UTC)
	f.pass(18000)
	s = b.summaries()
	if len(s) != 2 || fieldValue(t, s[1], "Jobs settled") != "? (?)" || !strings.Contains(s[1].Description, wantStale) {
		t.Fatalf("a summary with a stale proof feed: %+v", s)
	}
	if snap := f.board().Snapshot; snap == nil || snap.JobsSettled != nil || snap.Height == nil || *snap.Height != 18000 {
		t.Errorf("the snapshot keeps the height and nulls the stale figures: %+v", snap)
	}
	// Fresh again: the figures show unmarked, and a change is given from a known snapshot only.
	f.proof = func() (int, string) { return 200, proofJSON }
	f.clock = time.Date(2026, 10, 26, 6, 0, 0, 0, time.UTC)
	f.pass(35000)
	if got := fieldValue(t, b.lastLive(), "Jobs"); got != "17,083 total, 16,378 settled" {
		t.Errorf("a fresh feed: %q", got)
	}
	s = b.summaries()
	if got := fieldValue(t, s[len(s)-1], "Jobs settled"); got != "? (16,378)" {
		t.Errorf("a stale figure in the snapshot: %q", got)
	}
	f.proof = func() (int, string) { return 200, proofWith(16900, 3310, 66) }
	f.clock = time.Date(2026, 10, 27, 6, 0, 0, 0, time.UTC)
	f.pass(52000)
	s = b.summaries()
	if got := fieldValue(t, s[len(s)-1], "Jobs settled"); got != "+522 (16,900)" {
		t.Errorf("two fresh figures: %q", got)
	}
}

// An unreadable alert whose post failed still fires, as a finding whose post failed does: the board
// names it in red. That is when the alert webhook is down and the board is the only view.
func TestBoardNamesAnUndeliveredUnreadableAlert(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.summaryPostedNow()
	b := f.enableBoard()
	f.status = func() (int, string) { return 500, "" }
	f.hookCode = 500
	var out bytes.Buffer
	f.app.out = &out
	height := 100
	for range 2 {
		height += 60
		f.pass(height)
		f.advance(5 * time.Minute)
	}
	if e := b.lastLive(); e.Description != "No alert firing.\nUnreadable: grading, programme" || e.Color != colorUnreadable {
		t.Errorf("below the count of failed passes nothing fires: %q %x", e.Description, e.Color)
	}
	// Status counts its own failed read as the next run would, so it names the alert that run raises.
	out.Reset()
	f.app.cmdStatus()
	contains(t, "status", out.String(), "board    Alerts firing: grading-unreadable\n")
	height += 60
	if c := f.pass(height); c != 1 {
		t.Errorf("an alert that could not be posted must exit 1, got %d", c)
	}
	e := b.lastLive()
	if e.Description != "Alerts firing: grading-unreadable\nUnreadable: grading, programme" || e.Color != colorFiring {
		t.Errorf("an unreadable alert that was not delivered must be named and red: %q %x", e.Description, e.Color)
	}
	st, _, _ := loadState(f.dir, f.clock)
	if _, posted := st.Alerts["grading-unreadable"]; posted {
		t.Error("the post failed, yet the alert is on record")
	}
}

// A board that is off keeps no record, so that state.json reads again with a binary older than the board.
func TestBoardOffDropsItsRecord(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.summaryPostedNow()
	b := f.enableBoard()
	f.pass(100)
	raw, _ := os.ReadFile(statePath(f.dir))
	contains(t, "state.json", string(raw), `"board"`)
	p := filepath.Join(f.dir, boardWebhookFile)
	os.Remove(p)
	var out bytes.Buffer
	f.app.out = &out
	f.advance(5 * time.Minute)
	if c := f.pass(160); c != 0 {
		t.Fatalf("a pass with the board turned off: exit %d", c)
	}
	contains(t, "run log", out.String(), "board: off (no board-webhook file)")
	contains(t, "run log", out.String(), "board: its record is dropped (message 900000000000000001)")
	raw, _ = os.ReadFile(statePath(f.dir))
	// The decoder of the binary before the board: the same fields, and no unknown key allowed.
	var before struct {
		Blocks  blockState             `json:"blocks"`
		Unknown map[string]int         `json:"unknown"`
		Alerts  map[string]alertRecord `json:"alerts"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&before); err != nil {
		t.Errorf("a state written with the board off must decode as before the board: %v\n%s", err, raw)
	}
	// On again: a new message is posted and recorded.
	os.WriteFile(p, []byte(b.srv.URL+b.base+"\n"), 0o600)
	n := len(b.all())
	f.advance(5 * time.Minute)
	f.pass(220)
	calls := b.all()[n:]
	// The record of the last summary went with it, so a first summary follows the new message.
	if len(calls) != 2 || calls[0].method != http.MethodPost || calls[0].query != "wait=true" ||
		len(calls[1].embeds) != 1 || calls[1].embeds[0].Description != "First summary: no earlier figures to compare." {
		t.Errorf("a board on again must post a new message, then a first summary: %+v", calls)
	}
	if f.board().MessageID != "900000000000000002" {
		t.Errorf("the new message must be recorded: %q", f.board().MessageID)
	}
}

func TestBoardBudget(t *testing.T) {
	for readS, want := range map[int]time.Duration{1: 4 * time.Second, 20: 80 * time.Second, 22: 88 * time.Second, 23: 90 * time.Second, 600: 90 * time.Second} {
		if got := boardBudget(readS); got != want {
			t.Errorf("boardBudget(%d) = %v, want %v", readS, got, want)
		}
	}
}
