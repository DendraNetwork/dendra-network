package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// The slash-burst alert: the rise of the proof feed's slash counters within a window, judged on readings dated by
// the snapshot they come from.

// slashFeed is a proof feed whose snapshot was built at gen with the given running counters. Its recent list names
// a miner: nothing the alert posts may carry it.
func slashFeed(gen time.Time, events, total int64) string {
	return fmt.Sprintf(`{"refresh":{"current":true,"attempted_at":%d,"failing_since":null,"reason":null,"snapshot_generated_at":%d},`+
		`"jobs":{"total":10,"settled":9},"audit_outcomes":{"audits_opened":1,"verified":1,"in_progress":0},`+
		`"held":{"count":0,"total_udndr":0},"slashes":{"events":%d,"total_udndr":%d,`+
		`"recent":[{"job_id":"j1","miner_id":"miner-SECRET-ID","amount":1}]}}`, gen.Unix(), gen.Unix(), events, total)
}

// reading serves a snapshot built ten seconds ago with these counters and runs the check on the state.
func (f *fixture) reading(st *alertState, events, total int64) checkResult {
	f.t.Helper()
	body := slashFeed(f.clock.Add(-10*time.Second), events, total)
	f.proof = func() (int, string) { return 200, body }
	return f.app.checkProof(context.Background(), st, chainView{})
}

func burst(r checkResult) *finding {
	for i := range r.Findings {
		if r.Findings[i].Key == "slash-burst" {
			return &r.Findings[i]
		}
	}
	return nil
}

func TestRecordSlashesKeepsTheWindowAndBreaksTheSeries(t *testing.T) {
	const w = 3600
	s := func(at, ev, tot int64) slashSample { return slashSample{At: at, Events: ev, Total: tot} }
	var kept []slashSample
	for _, x := range []slashSample{s(0, 1, 10), s(300, 1, 10), s(300, 9, 99), s(1200, 2, 20)} {
		kept = recordSlashes(kept, x, w)
	}
	if len(kept) != 3 || kept[2].Events != 2 || kept[1].At != 300 || kept[1].Events != 1 {
		t.Errorf("the reading of a snapshot already held adds nothing: %+v", kept)
	}
	// a reading older than the window leaves it, the one exactly at its edge stays
	kept = recordSlashes(kept, s(3600, 3, 30), w)
	if kept[0].At != 0 {
		t.Errorf("a reading exactly one window old is inside it: %+v", kept)
	}
	kept = recordSlashes(kept, s(3601, 3, 30), w)
	if kept[0].At != 300 {
		t.Errorf("a reading older than the window is dropped: %+v", kept)
	}
	// a counter that went down starts a new series
	kept = recordSlashes(kept, s(3900, 0, 0), w)
	if len(kept) != 1 || kept[0].At != 3900 {
		t.Errorf("a counter that went down (jobs pruned) breaks the series: %+v", kept)
	}
	// the total going down alone breaks it too
	kept = recordSlashes([]slashSample{s(5000, 5, 50)}, s(5300, 5, 40), w)
	if len(kept) != 1 {
		t.Errorf("a total that went down breaks the series: %+v", kept)
	}
	if kept = recordSlashes([]slashSample{s(5000, 5, 50)}, s(5300, 4, 50), w); len(kept) != 1 {
		t.Errorf("a count of events that went down breaks the series: %+v", kept)
	}
	// the snapshot time going back breaks it
	kept = recordSlashes([]slashSample{s(9000, 1, 1)}, s(8000, 2, 2), w)
	if len(kept) != 1 || kept[0].At != 8000 {
		t.Errorf("a snapshot time that went back breaks the series: %+v", kept)
	}
	// the cap keeps the newest readings
	kept = nil
	for i := int64(0); i < maxSlashSamples+50; i++ {
		kept = recordSlashes(kept, s(i, i, i), 1<<40)
	}
	if len(kept) != maxSlashSamples || kept[len(kept)-1].At != maxSlashSamples+49 {
		t.Errorf("the cap: %d readings, newest %d", len(kept), kept[len(kept)-1].At)
	}
}

func TestSlashBurstFiresAtTheThresholdWithinTheWindow(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil) // 5 events within 1 h
	st := newState()
	if r := f.reading(&st, 100, 1_000_000); r.Err != nil || burst(r) != nil || !strings.Contains(r.Note, "no earlier reading") {
		t.Fatalf("a feed that already counts events is not a burst: the first reading has nothing to compare: %+v", r)
	}
	f.advance(5 * time.Minute)
	if r := f.reading(&st, 104, 1_400_000); burst(r) != nil {
		t.Fatalf("four events are under the threshold of five: %+v", r)
	}
	f.advance(5 * time.Minute)
	r := f.reading(&st, 105, 2_500_000)
	b := burst(r)
	if b == nil {
		t.Fatalf("five events within the hour fire: %+v", r)
	}
	for _, want := range []string{"5 new slash events", "10 min", "100 to 105", "1.50 DNDR", "from 5 events within 1 h"} {
		contains(t, "text", b.Text, want)
	}
	if b.Fingerprint != "x1" {
		t.Errorf("fingerprint %q", b.Fingerprint)
	}
	contains(t, "read", b.Read, "slashes.total_udndr")
	// the message never carries a miner the feed names
	if strings.Contains(b.Text+b.Read+r.Note, "miner") || strings.Contains(b.Text+b.Read+r.Note, "SECRET") {
		t.Errorf("a miner of the feed reached the message: %q %q", b.Text, r.Note)
	}
	// a new message only when the burst has doubled
	f.advance(5 * time.Minute)
	if b := burst(f.reading(&st, 109, 3_000_000)); b == nil || b.Fingerprint != "x1" {
		t.Errorf("nine events: still x1: %+v", b)
	}
	f.advance(5 * time.Minute)
	if b := burst(f.reading(&st, 110, 3_100_000)); b == nil || b.Fingerprint != "x2" {
		t.Errorf("ten events: x2: %+v", b)
	}
	// it ends when the window has slid past the burst
	for i := 0; i < 13; i++ {
		f.advance(5 * time.Minute)
		f.reading(&st, 110, 3_100_000)
	}
	if r := f.reading(&st, 110, 3_100_000); burst(r) != nil || r.Err != nil {
		t.Errorf("an hour later with no new event the burst is over: %+v", r)
	}
}

func TestSlashSlowEventsAreNoBurstAndTheWindowIsASetting(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	// one event every 20 minutes for six hours: three an hour, eighteen in all
	fired := func(settings map[string]string) bool {
		f.proofOn(settings)
		st := newState()
		for i := int64(0); i <= 18; i++ {
			if burst(f.reading(&st, 50+i, 100*i)) != nil {
				return true
			}
			f.advance(20 * time.Minute)
		}
		return false
	}
	if fired(nil) {
		t.Error("a steady three events an hour is never five within one hour")
	}
	if !fired(map[string]string{setSlashWindowH: "6"}) {
		t.Error("the same pace over a window of six hours is more than five events: the window is a setting")
	}
	if fired(map[string]string{setSlashEvents: "40", setSlashWindowH: "6"}) {
		t.Error("eighteen events are under a threshold of forty: the threshold is a setting")
	}
}

// After a counter went down (the feed pruned jobs), the burst that follows is judged on its own readings.
func TestSlashBurstAfterTheCounterWentDown(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	st := newState()
	f.reading(&st, 100, 1000)
	f.advance(5 * time.Minute)
	f.reading(&st, 20, 200)
	f.advance(5 * time.Minute)
	if r := f.reading(&st, 28, 280); burst(r) == nil {
		t.Errorf("eight new events after the drop fire; the drop must not hide them: %+v", r)
	}
}

// A feed that serves the same snapshot again (its builds fail) adds no reading and no event.
func TestSlashSnapshotServedTwiceCountsOnce(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	st := newState()
	gen := f.clock.Add(-2 * time.Minute)
	for i := 0; i < 4; i++ {
		body := slashFeed(gen, 100, 0)
		f.proof = func() (int, string) { return 200, body }
		f.app.checkProof(context.Background(), &st, chainView{})
		f.advance(time.Minute)
	}
	if len(st.Slashes) != 1 || st.Slashes[0].At != gen.Unix() {
		t.Errorf("the same snapshot four times is one reading, dated by the feed: %+v", st.Slashes)
	}
}

// Counters the feed could not measure are not zeros; counters it omits are.
func TestSlashCountersUnmeasuredAreUnreadable(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	gen := f.clock.Add(-10 * time.Second)
	refresh := fmt.Sprintf(`"refresh":{"current":true,"attempted_at":%d,"failing_since":null,"reason":null,"snapshot_generated_at":%d}`, gen.Unix(), gen.Unix())
	feed := func(slashes string) string {
		return `{` + refresh + `,"jobs":{},"audit_outcomes":{},"held":{},"slashes":` + slashes + `}`
	}
	for name, body := range map[string]string{
		"section null":  feed(`null`),
		"events null":   feed(`{"events":null,"total_udndr":5}`),
		"total null":    feed(`{"events":2,"total_udndr":null}`),
		"events <0":     feed(`{"events":-1,"total_udndr":5}`),
		"total as text": feed(`{"events":1,"total_udndr":"5"}`),
		"no section":    `{` + refresh + `,"jobs":{},"audit_outcomes":{},"held":{}}`,
	} {
		st := newState()
		body := body
		f.proof = func() (int, string) { return 200, body }
		r := f.app.checkProof(context.Background(), &st, chainView{})
		if r.Err == nil || len(r.Findings) != 0 || len(st.Slashes) != 0 {
			t.Errorf("%s must be unreadable and record nothing: %+v %+v", name, r, st.Slashes)
		}
	}
	st := newState()
	body := feed(`{}`)
	f.proof = func() (int, string) { return 200, body }
	if r := f.app.checkProof(context.Background(), &st, chainView{}); r.Err != nil || len(st.Slashes) != 1 || st.Slashes[0].Events != 0 {
		t.Errorf("a slashes section that omits its numbers is a measured zero: %+v %+v", r, st.Slashes)
	}
}

// A feed that cannot be read leaves the readings as they were: unknown is not a reset.
func TestSlashReadingsSurviveAnUnreadablePass(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	st := newState()
	f.reading(&st, 100, 0)
	f.advance(5 * time.Minute)
	f.proof = func() (int, string) { return 500, "" }
	if r := f.app.checkProof(context.Background(), &st, chainView{}); r.Err == nil {
		t.Fatal("an unreadable feed is an error")
	}
	if len(st.Slashes) != 1 {
		t.Fatalf("the readings are kept: %+v", st.Slashes)
	}
	f.advance(5 * time.Minute)
	if r := f.reading(&st, 106, 0); burst(r) == nil {
		t.Errorf("the burst is judged against the reading kept before the outage: %+v", r)
	}
}

// A whole pass: the burst reaches the owner once, ends by itself, and the message holds nothing private.
func TestSlashBurstReachesTheOwnerOnceAndResolves(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	events := int64(0)
	f.proof = func() (int, string) { return 200, slashFeed(f.clock.Add(-10*time.Second), events, events*20000) }
	for i := 0; i < 3; i++ {
		f.run()
		f.advance(5 * time.Minute)
	}
	if m := f.messages(); len(m) != 0 {
		t.Fatalf("a quiet slash counter posts nothing: %q", m)
	}
	events = 6
	f.run()
	m := f.messages()
	if len(m) != 1 || !strings.Contains(m[0], "firing slash-burst") || !strings.Contains(m[0], "6 new slash events") {
		t.Fatalf("messages %q", m)
	}
	for _, leak := range []string{"miner", "SECRET", "hook"} {
		if strings.Contains(m[0], leak) {
			t.Errorf("the message carries %q: %q", leak, m[0])
		}
	}
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 1 {
		t.Fatalf("the same burst twice within the reminder time: %q", m)
	}
	for i := 0; i < 14; i++ {
		f.advance(5 * time.Minute)
		f.run()
	}
	if m := f.messages(); len(m) != 2 || !strings.Contains(m[1], "resolved slash-burst") {
		t.Fatalf("an hour with no new event must end it: %q", m)
	}
}

func TestSlashSettings(t *testing.T) {
	f := newFixture(t)
	f.setConfig(map[string]string{})
	if f.app.cfg.slashN != 5 || f.app.cfg.slashWinH != 1 {
		t.Errorf("defaults: 5 events within 1 h: %d %d", f.app.cfg.slashN, f.app.cfg.slashWinH)
	}
	env := func(k, v string) func(string) string {
		return func(n string) string {
			switch n {
			case "HOME":
				return f.home
			case k:
				return v
			}
			return ""
		}
	}
	for _, bad := range []string{"0", "-1", "x", "1.5"} {
		if _, err := loadConfig(env(setSlashEvents, bad)); err == nil {
			t.Errorf("a threshold of %q must be refused", bad)
		}
	}
	for _, bad := range []string{"0", "-1", "49", "x", "1.5"} {
		if _, err := loadConfig(env(setSlashWindowH, bad)); err == nil {
			t.Errorf("a window of %q must be refused", bad)
		}
	}
	for _, ok := range []string{"1", "24", "48"} {
		if _, err := loadConfig(env(setSlashWindowH, ok)); err != nil {
			t.Errorf("a window of %q: %v", ok, err)
		}
	}
}

// The readings live in state.json only while the check runs: with it skipped they go, and the file reads again
// with a binary older than the check, whose decoder refuses a key it does not know.
func TestSlashReadingsLeaveTheStateWhenTheCheckIsSkipped(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	f.proof = func() (int, string) { return 200, slashFeed(f.clock.Add(-10*time.Second), 3, 0) }
	f.run()
	raw, _ := os.ReadFile(statePath(f.dir))
	contains(t, "state.json", string(raw), `"slashes"`)
	f.setConfig(map[string]string{setSkip: "proof"})
	f.advance(5 * time.Minute)
	f.run()
	raw, _ = os.ReadFile(statePath(f.dir))
	var before struct {
		/*
		*/
		Blocks  blockState             `json:"blocks"`
		Unknown map[string]int         `json:"unknown"`
		Alerts  map[string]alertRecord `json:"alerts"`
		Board   *boardState            `json:"board"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&before); err != nil {
		t.Errorf("a state written with the proof check skipped must decode as before it: %v\n%s", err, raw)
	}
}
