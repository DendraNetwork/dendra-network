package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The summary of the board is posted once per period of DENDRA_ALERT_BOARD_SUMMARY_EVERY_H hours, the
// periods starting at 00:00 UTC. The clock of the fixture is set by hand; no test reads a real clock.

func TestBoardSummaryEveryFourHours(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.capacity = func() (int, string) { return 200, capacityJSON }
	f.status = func() (int, string) { return 200, programmeJSON }
	f.setConfig(map[string]string{setAccepted: "0,1,6"})
	if f.app.cfg.everyH != 4 {
		t.Fatalf("the default period: %d h", f.app.cfg.everyH)
	}
	b := f.enableBoard()
	var out bytes.Buffer
	f.app.out = &out
	at := func(h, m int) { f.clock = time.Date(2026, 10, 24, h, m, 0, 0, time.UTC) }

	// 00:05: the first summary, with nothing to compare.
	at(0, 5)
	if c := f.pass(1000); c != 0 {
		t.Fatalf("exit %d", c)
	}
	s := b.summaries()
	if len(s) != 1 {
		t.Fatalf("one summary at 00:05: %d", len(s))
	}
	if s[0].Title != "Dendra network, summary" || s[0].Description != "First summary: no earlier figures to compare." ||
		s[0].Footer.Text != "Posted every 4 h by dendra-alert" {
		t.Errorf("first summary: %q %q %q", s[0].Title, s[0].Description, s[0].Footer.Text)
	}
	for name, want := range map[string]string{
		"Blocks": "? (height 1,000)", "Jobs settled": "? (16,378)", "Audits opened": "? (3,304)",
		"Concluded by a jury": "? (65)", "Nodes": "29 live, 26 proven", "Judges active now": "15",
		"Season day": "22", "Alerts firing now": "none",
	} {
		if got := fieldValue(t, s[0], name); got != want {
			t.Errorf("first summary %s: want %q, got %q", name, want, got)
		}
	}
	for _, c := range b.all() {
		if len(c.embeds) == 1 && c.embeds[0].Title == summaryTitle && (c.method != http.MethodPost || c.path != b.base || c.query != "") {
			t.Errorf("a summary must be a new message: %+v", c)
		}
	}
	bs := f.board()
	if bs.SummaryDate != "2026-10-24" || bs.SummaryAt != f.clock.Unix() || bs.Snapshot == nil ||
		bs.Snapshot.Height == nil || *bs.Snapshot.Height != 1000 || *bs.Snapshot.JobsSettled != 16378 {
		t.Fatalf("the summary must record its date, time and figures: %+v %+v", bs, bs.Snapshot)
	}
	contains(t, "run log", out.String(), "board: summary posted (period of 2026-10-24 00:00 UTC)")

	// 03:55, the same period: nothing.
	at(3, 55)
	f.pass(3820)
	if len(b.summaries()) != 1 {
		t.Fatalf("a second summary in the period of 00:00: %d", len(b.summaries()))
	}

	// 04:00: the next period.
	at(4, 0)
	f.proof = func() (int, string) { return 200, proofWith(16898, 3316, 68) }
	f.pass(3880)
	s = b.summaries()
	if len(s) != 2 {
		t.Fatalf("one summary at 04:00: %d", len(s))
	}
	if s[1].Description != "From 2026-10-24 00:05 to 2026-10-24 04:00 UTC" {
		t.Errorf("description: %q", s[1].Description)
	}
	for name, want := range map[string]string{
		"Blocks": "+2,880 (height 3,880)", "Jobs settled": "+520 (16,898)", "Audits opened": "+12 (3,316)",
		"Concluded by a jury": "+3 (68)",
	} {
		if got := fieldValue(t, s[1], name); got != want {
			t.Errorf("second summary %s: want %q, got %q", name, want, got)
		}
	}
	contains(t, "run log", out.String(), "board: summary posted (period of 2026-10-24 04:00 UTC)")

	// 08:00, the post fails: the pass exits 1, nothing is recorded, and the next pass tries again.
	at(8, 0)
	b.postCode = 500
	if c := f.pass(6760); c != 1 {
		t.Errorf("a failed summary must exit 1, got %d", c)
	}
	if bs := f.board(); bs.SummaryAt != time.Date(2026, 10, 24, 4, 0, 0, 0, time.UTC).Unix() {
		t.Fatalf("a failed summary was recorded: %+v", bs)
	}
	contains(t, "run log", out.String(), "board: the summary was not posted: delivery failed: HTTP 500")
	b.postCode = 0
	at(8, 5)
	if c := f.pass(6820); c != 0 {
		t.Fatalf("exit %d", c)
	}
	s = b.summaries()
	if len(s) != 4 {
		t.Fatalf("the retried summary: %d calls", len(s))
	}
	if s[3].Description != "From 2026-10-24 04:00 to 2026-10-24 08:05 UTC" {
		t.Errorf("the retried summary: %q", s[3].Description)
	}
	at(11, 59)
	f.pass(9000)
	if len(b.summaries()) != 4 {
		t.Fatalf("a summary after the retry, in the same period: %d", len(b.summaries()))
	}

	// A figure that cannot be read is stored as null and gives "?" in the next summary.
	at(12, 0)
	f.proof = func() (int, string) { return 500, "" }
	f.pass(9060)
	raw, _ := os.ReadFile(statePath(f.dir))
	for _, key := range []string{`"jobs_settled": null`, `"audits_opened": null`, `"audits_concluded": null`} {
		contains(t, "state.json", string(raw), key)
	}
	if snap := f.board().Snapshot; snap == nil || snap.Height == nil || *snap.Height != 9060 || snap.JobsSettled != nil {
		t.Errorf("the snapshot keeps what was read and nulls what was not: %+v", snap)
	}
	s = b.summaries()
	if got := fieldValue(t, s[len(s)-1], "Jobs settled"); got != "? (?)" {
		t.Errorf("unreadable now: %q", got)
	}
	at(16, 0)
	f.proof = func() (int, string) { return 200, proofWith(17000, 3320, 70) }
	f.pass(12000)
	s = b.summaries()
	last := s[len(s)-1]
	if got := fieldValue(t, last, "Jobs settled"); got != "? (17,000)" {
		t.Errorf("unknown in the snapshot: %q", got)
	}
	if got := fieldValue(t, last, "Blocks"); got != "+2,940 (height 12,000)" {
		t.Errorf("a known figure still compares: %q", got)
	}
}

// A pass that comes after several missed periods posts one summary, not one per period.
func TestBoardSummaryAfterMissedPeriods(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	b := f.enableBoard()
	h := int64(1000)
	st := newState()
	st.Board = &boardState{SummaryDate: "2026-10-24", SummaryAt: time.Date(2026, 10, 24, 1, 0, 0, 0, time.UTC).Unix(),
		Snapshot: &boardSnapshot{Height: &h}}
	if err := saveState(f.dir, st); err != nil {
		t.Fatal(err)
	}
	f.clock = time.Date(2026, 10, 24, 9, 10, 0, 0, time.UTC)
	if c := f.pass(2000); c != 0 {
		t.Fatalf("exit %d", c)
	}
	s := b.summaries()
	if len(s) != 1 {
		t.Fatalf("one summary at 09:10 after the one of 01:00: %d", len(s))
	}
	if s[0].Description != "From 2026-10-24 01:00 to 2026-10-24 09:10 UTC" || fieldValue(t, s[0], "Blocks") != "+1,000 (height 2,000)" {
		t.Errorf("the summary after missed periods: %q %q", s[0].Description, fieldValue(t, s[0], "Blocks"))
	}
	f.advance(5 * time.Minute)
	f.pass(2060)
	f.clock = time.Date(2026, 10, 24, 11, 59, 0, 0, time.UTC)
	f.pass(2300)
	if len(b.summaries()) != 1 {
		t.Fatalf("a second summary in the period of 08:00: %d", len(b.summaries()))
	}
	f.clock = time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	f.pass(2360)
	if len(b.summaries()) != 2 {
		t.Fatalf("no summary in the period of 12:00: %d", len(b.summaries()))
	}
}

// With a period of 24 hours the board posts once per UTC day, from 00:00 UTC.
func TestBoardSummaryOncePerUTCDay(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.setConfig(map[string]string{setBoardEvery: "24"})
	b := f.enableBoard()
	var out bytes.Buffer
	f.app.out = &out
	f.pass(1000)
	s := b.summaries()
	if len(s) != 1 || s[0].Footer.Text != "Posted once per UTC day by dendra-alert" {
		t.Fatalf("the first summary of the day: %+v", s)
	}
	contains(t, "run log", out.String(), "board: summary posted (period of 2026-10-24 00:00 UTC)")
	f.clock = time.Date(2026, 10, 24, 23, 59, 0, 0, time.UTC)
	f.pass(2000)
	if len(b.summaries()) != 1 {
		t.Fatalf("a second summary the same UTC date: %d", len(b.summaries()))
	}
	f.clock = time.Date(2026, 10, 25, 0, 0, 0, 0, time.UTC)
	f.pass(2010)
	s = b.summaries()
	if len(s) != 2 || s[1].Description != "From 2026-10-24 06:00 to 2026-10-25 00:00 UTC" {
		t.Fatalf("the summary of the next UTC date: %+v", s)
	}
	if bs := f.board(); bs.SummaryDate != "2026-10-25" {
		t.Errorf("the date of the post: %q", bs.SummaryDate)
	}
	f.advance(5 * time.Minute)
	f.pass(2070)
	if len(b.summaries()) != 2 {
		t.Fatalf("a second summary on 2026-10-25: %d", len(b.summaries()))
	}
}

// dailyState is the state.json the chain host holds, as the binary that posted once per UTC day
// wrote it (commit e84af52, saveState): its last summary at 2026-10-31T01:00:01Z.
const dailyState = `{
  "blocks": {
    "height": 412000,
    "moved_at": 1793408400,
    "seen": true
  },
  "unknown": {},
  "alerts": {},
  "board": {
    "message_id": "900000000000000007",
    "summary_date": "2026-10-31",
    "summary_at": 1793408401,
    "snapshot": {
      "height": 411500,
      "jobs_settled": 16000,
      "audits_opened": 3300,
      "audits_concluded": null
    }
  }
}
`

// The new binary reads that file unchanged and waits for the next period (04:00 UTC with the default
// of 4 hours); what it writes back still reads with the decoder of the binary before it.
func TestBoardStateFromTheDailyBinary(t *testing.T) {
	if got := time.Unix(1793408401, 0).UTC(); !got.Equal(time.Date(2026, 10, 31, 1, 0, 1, 0, time.UTC)) {
		t.Fatalf("the fixture time is %s", got)
	}
	st := newState()
	if err := decodeState([]byte(dailyState), &st); err != nil || st.Board == nil || st.Board.SummaryAt != 1793408401 ||
		st.Board.SummaryDate != "2026-10-31" || st.Board.Snapshot == nil || *st.Board.Snapshot.Height != 411500 ||
		st.Board.Snapshot.AuditsConcluded != nil {
		t.Fatalf("the state of the daily binary must decode strictly: %v %+v", err, st.Board)
	}
	f := newFixture(t)
	f.healthy()
	b := f.enableBoard()
	if err := os.WriteFile(statePath(f.dir), []byte(dailyState), 0o600); err != nil {
		t.Fatal(err)
	}
	f.clock = time.Date(2026, 10, 31, 3, 59, 0, 0, time.UTC)
	if c := f.pass(412500); c != 0 {
		t.Fatalf("exit %d", c)
	}
	if len(b.summaries()) != 0 {
		t.Fatalf("a summary before 04:00 UTC: %d", len(b.summaries()))
	}
	if bs := f.board(); bs.SummaryAt != 1793408401 || bs.SummaryDate != "2026-10-31" {
		t.Fatalf("the summary on record changed: %+v", bs)
	}
	f.clock = time.Date(2026, 10, 31, 4, 0, 0, 0, time.UTC)
	if c := f.pass(412560); c != 0 {
		t.Fatalf("exit %d", c)
	}
	s := b.summaries()
	if len(s) != 1 || s[0].Description != "From 2026-10-31 01:00 to 2026-10-31 04:00 UTC" {
		t.Fatalf("the summary of 04:00: %+v", s)
	}
	for name, want := range map[string]string{
		"Blocks": "+1,060 (height 412,560)", "Jobs settled": "+378 (16,378)", "Audits opened": "+4 (3,304)",
		"Concluded by a jury": "? (65)",
	} {
		if got := fieldValue(t, s[0], name); got != want {
			t.Errorf("%s: want %q, got %q", name, want, got)
		}
	}
	raw, err := os.ReadFile(statePath(f.dir))
	if err != nil {
		t.Fatal(err)
	}
	var before struct {
		Blocks  blockState             `json:"blocks"`
		Unknown map[string]int         `json:"unknown"`
		Alerts  map[string]alertRecord `json:"alerts"`
		Board   *struct {
			MessageID   string `json:"message_id"`
			SummaryDate string `json:"summary_date"`
			SummaryAt   int64  `json:"summary_at"`
			Snapshot    *struct {
				Height          *int64 `json:"height"`
				JobsSettled     *int64 `json:"jobs_settled"`
				AuditsOpened    *int64 `json:"audits_opened"`
				AuditsConcluded *int64 `json:"audits_concluded"`
			} `json:"snapshot"`
		} `json:"board"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&before); err != nil || before.Board == nil || before.Board.SummaryDate != "2026-10-31" ||
		before.Board.SummaryAt != f.clock.Unix() {
		t.Errorf("the state written back must read with the daily binary: %v\n%s", err, raw)
	}
}

func TestBoardSettings(t *testing.T) {
	for _, v := range []string{"0", "5", "7", "25", "48", "-4", "x", "4.0", "4h"} {
		env := map[string]string{"HOME": t.TempDir(), setBoardEvery: v}
		_, err := loadConfig(func(k string) string { return env[k] })
		if err == nil {
			t.Errorf("%s=%q was accepted", setBoardEvery, v)
			continue
		}
		if !strings.Contains(err.Error(), "1, 2, 3, 4, 6, 8, 12 or 24") {
			t.Errorf("%s=%q: the error must name the allowed values: %v", setBoardEvery, v, err)
		}
	}
	for _, v := range []string{"1", "2", "3", "4", "6", "8", "12", "24"} {
		env := map[string]string{"HOME": t.TempDir(), setBoardEvery: v}
		if c, err := loadConfig(func(k string) string { return env[k] }); err != nil || strconv.Itoa(c.everyH) != v {
			t.Errorf("%s=%q was refused: %v", setBoardEvery, v, err)
		}
	}
	env := map[string]string{"HOME": t.TempDir(), setProof: "ftp://x"}
	if _, err := loadConfig(func(k string) string { return env[k] }); err == nil {
		t.Error("a proof feed that is not http was accepted")
	}
	c, err := loadConfig(func(k string) string { return map[string]string{"HOME": "/h"}[k] })
	if err != nil || c.proof != "http://127.0.0.1:8090/proof" || c.everyH != 4 {
		t.Errorf("defaults: %q %d %v", c.proof, c.everyH, err)
	}
}

// A last summary on record from a later period (a clock stepped back, or a state from a host whose
// clock ran ahead) does not silence the summary: the next pass posts one and says why.
func TestBoardSummaryRecordAheadOfTheClock(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	b := f.enableBoard()
	var out bytes.Buffer
	f.app.out = &out
	ahead := time.Date(2027, 10, 24, 1, 0, 0, 0, time.UTC)
	st := newState()
	st.Board = &boardState{SummaryDate: "2027-10-24", SummaryAt: ahead.Unix()}
	if err := saveState(f.dir, st); err != nil {
		t.Fatal(err)
	}
	f.clock = time.Date(2026, 10, 24, 9, 10, 0, 0, time.UTC)
	if !summaryDue(&boardState{SummaryDate: "2027-10-24", SummaryAt: ahead.Unix()}, f.clock, 4) {
		t.Fatal("a summary on record a year ahead must count as due")
	}
	if c := f.pass(2000); c != 0 {
		t.Fatalf("exit %d", c)
	}
	if len(b.summaries()) != 1 {
		t.Fatalf("one summary with a record ahead of the clock: %d", len(b.summaries()))
	}
	contains(t, "run log", out.String(), "board: the last summary on record (2027-10-24 01:00 UTC) is later than the clock")
	if bs := f.board(); bs.SummaryAt != f.clock.Unix() || bs.SummaryDate != "2026-10-24" {
		t.Fatalf("the summary posted now is the one on record: %+v", bs)
	}
	f.advance(5 * time.Minute)
	f.pass(2060)
	if len(b.summaries()) != 1 {
		t.Fatalf("a second summary in the period of 08:00: %d", len(b.summaries()))
	}
}

// The setting of the binary that posted once per UTC day is ignored, not refused: a settings file
// that still holds it keeps the alerts running, and every run logs a note.
func TestRetiredBoardHourSetting(t *testing.T) {
	const old = "DENDRA_ALERT_BOARD_DAILY_HOUR_UTC"
	home := t.TempDir()
	dir := filepath.Join(home, ".dendra-alert")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings"), []byte(old+"=6\n"+setStallS+"=120\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(func(k string) string { return map[string]string{"HOME": home}[k] })
	if err != nil {
		t.Fatalf("a settings file with the retired setting must load: %v", err)
	}
	if c.everyH != 4 || c.stallS != 120 || len(c.notes) != 1 {
		t.Fatalf("the retired setting must be ignored with one note: %d %d %q", c.everyH, c.stallS, c.notes)
	}
	contains(t, "note", c.notes[0], old+" is no longer read ("+setBoardEvery+" replaced it)")
	if _, ok := c.fromFile[old]; ok {
		t.Error("the retired setting stays in the settings read")
	}
	c, err = loadConfig(func(k string) string { return map[string]string{"HOME": t.TempDir(), old: "6"}[k] })
	if err != nil || len(c.notes) != 1 {
		t.Errorf("the retired setting in the environment: %v %q", err, c.notes)
	}
	c, err = loadConfig(func(k string) string { return map[string]string{"HOME": t.TempDir()}[k] })
	if err != nil || len(c.notes) != 0 {
		t.Errorf("no retired setting, no note: %v %q", err, c.notes)
	}

	f := newFixture(t)
	f.healthy()
	f.setConfig(map[string]string{old: "6"})
	var out bytes.Buffer
	f.app.out = &out
	if code := f.pass(1000); code != 0 {
		t.Fatalf("exit %d", code)
	}
	contains(t, "run log", out.String(), "settings: "+old+" is no longer read")
	out.Reset()
	f.app.cmdStatus()
	contains(t, "status", out.String(), "settings: "+old+" is no longer read")
}

func TestSummaryPeriod(t *testing.T) {
	day := time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)
	for _, n := range []int{1, 2, 3, 4, 6, 8, 12, 24} {
		start := summaryPeriod(day.Unix(), n)
		if got := summaryPeriod(day.Add(-time.Second).Unix(), n); got != start-1 {
			t.Errorf("every %d h: the second before 00:00 UTC is in period %d, want %d", n, got, start-1)
		}
		if got := summaryPeriod(day.Add(24*time.Hour-time.Second).Unix(), n); got != start+int64(24/n)-1 {
			t.Errorf("every %d h: the last second of the day is in period %d, want %d", n, got, start+int64(24/n)-1)
		}
	}
	if summaryPeriod(-1, 4) != -1 || summaryPeriod(0, 4) != 0 {
		t.Error("the periods are floored, before the epoch too")
	}
}
