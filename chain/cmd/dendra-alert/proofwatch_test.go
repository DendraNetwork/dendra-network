package main

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The proof check reads the age of the snapshot the proof feed serves, and answers in three ways: fresh, old,
// unreadable. An unreadable feed is never fresh.

// proofServed is the proof feed as it is when it serves a snapshot built age ago. A failing feed keeps serving
// its last snapshot, with current false and the time its builds began to fail.
func proofServed(f *fixture, age time.Duration, failingSince *time.Time, reason string) string {
	since := "null"
	if failingSince != nil {
		since = fmt.Sprint(failingSince.Unix())
	}
	refresh := fmt.Sprintf(`"refresh":{"current":%v,"attempted_at":%d,"failing_since":%s,"reason":%q,"snapshot_generated_at":%d}`,
		failingSince == nil, f.clock.Unix(), since, reason, f.clock.Add(-age).Unix())
	return strings.Replace(proofJSON, freshRefresh, refresh, 1)
}

func (f *fixture) serveProof(body string) {
	f.proof = func() (int, string) { return 200, body }
}

func TestProofCheckAnswersFreshOldOrUnreadable(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	st := newState()

	// fresh, up to and including the limit
	for _, age := range []time.Duration{0, 30 * time.Second, 300 * time.Second} {
		f.serveProof(proofServed(f, age, nil, ""))
		if r := f.app.checkProof(ctx, &st, chainView{}); r.Err != nil || len(r.Findings) != 0 || !strings.Contains(r.Note, "fresh") {
			t.Errorf("a snapshot %v old is fresh: %+v", age, r)
		}
	}

	// old: one second past the limit, and well past it, with and without a failing refresh
	since := f.clock.Add(-21 * time.Minute)
	for _, c := range []struct {
		age     time.Duration
		failing *time.Time
		fp      string
	}{
		{301 * time.Second, nil, "old"},
		{20 * time.Minute, &since, "old, refresh failing"},
	} {
		f.serveProof(proofServed(f, c.age, c.failing, "refresh failed (OSError)"))
		r := f.app.checkProof(ctx, &st, chainView{})
		if r.Err != nil || len(r.Findings) != 1 || r.Findings[0].Key != "proof-stale" || r.Findings[0].Fingerprint != c.fp {
			t.Fatalf("a snapshot %v old is old: %+v", c.age, r)
		}
		txt := r.Findings[0].Text
		contains(t, "text", txt, fmt.Sprintf("%d min ago", int(c.age.Minutes())))
		contains(t, "text", txt, "limit 300 s")
		if c.failing != nil {
			contains(t, "text", txt, "failing since 2026-10-24 05:39 UTC")
		}
		// The reason the feed gives is its own words about its own failure: it is not quoted.
		if strings.Contains(txt, "OSError") || strings.Contains(txt, "refresh failed") || strings.Contains(r.Findings[0].Read, "OSError") {
			t.Errorf("the feed's reason text reached the message: %q", txt)
		}
	}
	// The limit is a setting.
	f.proofOn(map[string]string{setProofMaxAgeS: "900"})
	f.serveProof(proofServed(f, 10*time.Minute, nil, ""))
	if r := f.app.checkProof(ctx, &st, chainView{}); len(r.Findings) != 0 {
		t.Errorf("ten minutes is inside a limit of 900 s: %+v", r)
	}
	f.proofOn(nil)

	// unreadable: never fresh, never old, always an error
	noSection := strings.Replace(proofServed(f, 5*time.Second, nil, ""), `"jobs":{"total":17083,"settled":16378},`, ``, 1)
	zero := strings.Replace(proofJSON, `"snapshot_generated_at":1792821480`, `"snapshot_generated_at":0`, 1)
	negative := strings.Replace(proofJSON, `"snapshot_generated_at":1792821480`, `"snapshot_generated_at":-5`, 1)
	asText := strings.Replace(proofJSON, `"snapshot_generated_at":1792821480`, `"snapshot_generated_at":"yesterday"`, 1)
	ahead := strings.Replace(proofJSON, `"snapshot_generated_at":1792821480`, fmt.Sprintf(`"snapshot_generated_at":%d`, f.clock.Add(time.Hour).Unix()), 1)
	for name, c := range map[string]struct {
		code int
		body string
	}{
		"http error":                     {500, ""},
		"not json":                       {200, "<html>"},
		"null":                           {200, "null"},
		"no refresh section":             {200, `{"jobs":{},"audit_outcomes":{},"held":{},"slashes":{}}`},
		"not built yet":                  {200, notBuiltProof},
		"builds failed, nothing kept":    {200, `{"refresh":{"current":false,"attempted_at":1792821540,"failing_since":1792821300,"reason":"x","snapshot_generated_at":null}}`},
		"a section missing":              {200, noSection},
		"snapshot time zero":             {200, zero},
		"snapshot time negative":         {200, negative},
		"snapshot time is text":          {200, asText},
		"snapshot time ahead of clock":   {200, ahead},
		"no current flag in the refresh": {200, strings.Replace(proofJSON, `"current":true,`, ``, 1)},
	} {
		c := c
		f.proof = func() (int, string) { return c.code, c.body }
		r := f.app.checkProof(ctx, &st, chainView{})
		if r.Err == nil || len(r.Findings) != 0 {
			t.Errorf("%s must be unreadable, neither fresh nor old: %+v", name, r)
		}
	}
}

// An unreadable feed is not a quiet one: the unreadable alert follows after the passes the setting allows, and
// ends when the feed answers.
func TestProofUnreadableRaisesItsAlertAndEnds(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	f.proof = func() (int, string) { return 503, "" }
	for i := 0; i < 2; i++ {
		f.advance(5 * time.Minute)
		f.run()
	}
	if m := f.messages(); len(m) != 0 {
		t.Fatalf("below the count of failed passes nothing is posted: %q", m)
	}
	f.advance(5 * time.Minute)
	f.run()
	m := f.messages()
	if len(m) != 1 || !strings.Contains(m[0], "proof-unreadable") || !strings.Contains(m[0], "HTTP 503") {
		t.Fatalf("the third failed pass must post the unreadable alert: %q", m)
	}
	f.proof = func() (int, string) { return 200, proofServed(f, 10*time.Second, nil, "") }
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 2 || !strings.Contains(m[1], "resolved proof-unreadable") {
		t.Fatalf("a feed that answers must resolve it: %q", m)
	}
}

// A whole pass: the old snapshot reaches the owner once, the feed catching up ends it, and nothing the feed or the
// host holds privately goes into the message.
func TestProofStaleReachesTheOwnerOnceAndResolves(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.proofOn(nil)
	since := f.clock.Add(-40 * time.Minute)
	stale := func() string {
		return proofServed(f, 30*time.Minute, &since, "refresh failed (SECRETTOKEN-9 /var/log/proof.log line 12: Traceback)")
	}
	f.proof = func() (int, string) { return 200, stale() }
	f.run()
	m := f.messages()
	if len(m) != 1 || !strings.Contains(m[0], "firing proof-stale") || !strings.Contains(m[0], "30 min ago") {
		t.Fatalf("messages %q", m)
	}
	for _, leak := range []string{"SECRETTOKEN", "/var/log", "Traceback", "hook"} {
		if strings.Contains(m[0], leak) {
			t.Errorf("the message carries %q: %q", leak, m[0])
		}
	}
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 1 {
		t.Fatalf("the same old snapshot twice within the reminder time: %q", m)
	}
	f.proof = func() (int, string) { return 200, proofServed(f, 15*time.Second, nil, "") }
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 2 || !strings.Contains(m[1], "resolved proof-stale") {
		t.Fatalf("a fresh snapshot must resolve it: %q", m)
	}
}

// A stop the owner planned leaves the feed old, then silent. The note records it, nothing is posted, and only for
// that stop: a chain that moved on, a stop past the grace, a height never seen are all failures.
func TestProofAndPlannedStop(t *testing.T) {
	ctx := context.Background()
	const plan = 5000
	f := planFixture(t, plan)
	f.healthy()
	f.proofOn(map[string]string{setPlanHeight: "5000"})
	oldFeed := func() { f.proof = func() (int, string) { return 200, proofServed(f, 40*time.Minute, nil, "") } }
	chainAt := func(h int64) {
		f.rpc = func() (int, string) {
			return 200, rpcJSON(fmt.Sprint(h), f.clock.Add(-40*time.Minute).Format(time.RFC3339Nano), false)
		}
	}
	// the state the blocks check keeps: the chain has stood at that height since movedAgo
	eval := func(movedAgo time.Duration, height int64) checkResult {
		st := newState()
		st.Blocks = blockState{Height: height, MovedAt: f.clock.Add(-movedAgo).Unix(), Seen: true}
		for _, nr := range f.app.evaluate(ctx, &st) {
			if nr.name == "proof" {
				return nr.res
			}
		}
		t.Fatal("no proof result")
		return checkResult{}
	}

	chainAt(plan - 1)
	oldFeed()
	if r := eval(time.Hour, plan-1); r.Err != nil || len(r.Findings) != 0 || !strings.Contains(r.Note, "planned stop") {
		t.Errorf("an old feed at the planned stop is not an alert: %+v", r)
	}
	f.proof = func() (int, string) { return 503, "" }
	if r := eval(time.Hour, plan-1); r.Err != nil || len(r.Findings) != 0 || !strings.Contains(r.Note, "not read") {
		t.Errorf("a feed that is silent at the planned stop is not an alert either, and the note says it was not read: %+v", r)
	}
	oldFeed()
	if r := eval(7*time.Hour, plan-1); len(r.Findings) != 1 {
		t.Errorf("past the grace the same stop is a failure: %+v", r)
	}
	chainAt(plan + 12)
	if r := eval(time.Hour, plan+12); len(r.Findings) != 1 {
		t.Errorf("a chain that passed the plan has no stop to excuse: %+v", r)
	}
	chainAt(plan - 1)
	f.proof = func() (int, string) { return 503, "" }
	f.proofOn(map[string]string{setPlanHeight: "4000"})
	if r := eval(time.Hour, plan-1); r.Err == nil {
		t.Errorf("a stop that is not the planned one is not excused: %+v", r)
	}
	// At the stop the node has usually exited: its RPC answers nothing, and the last height it gave is the one
	// that counts, within the grace.
	f.proofOn(map[string]string{setPlanHeight: "5000"})
	oldFeed()
	f.rpc = func() (int, string) { return 500, "" }
	if r := eval(time.Hour, plan-1); r.Err != nil || len(r.Findings) != 0 || !strings.Contains(r.Note, "planned stop") {
		t.Errorf("a node that exited at the planned stop is that stop: %+v", r)
	}
	if r := eval(7*time.Hour, plan-1); len(r.Findings) != 1 {
		t.Errorf("a node silent past the grace is a failure: %+v", r)
	}
	// the blocks check left out: its last reading is all there is, and the grace still bounds it
	f.proofOn(map[string]string{setPlanHeight: "5000", setSkip: "blocks"})
	if r := eval(time.Hour, plan-1); len(r.Findings) != 0 {
		t.Errorf("the last height seen decides: %+v", r)
	}
	if r := eval(7*time.Hour, plan-1); len(r.Findings) != 1 {
		t.Errorf("and the grace ends it: %+v", r)
	}
	// no height was ever seen: nothing is excused
	f.proofOn(map[string]string{setPlanHeight: "5000"})
	st := newState()
	for _, nr := range f.app.evaluate(ctx, &st) {
		if nr.name == "proof" && len(nr.res.Findings) != 1 {
			t.Errorf("with no height ever seen an old feed fires: %+v", nr.res)
		}
	}
}

// The board names a check and a source that share a name once.
func TestBoardNamesTheProofCheckAndFeedOnce(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.capacity = func() (int, string) { return 200, capacityJSON }
	f.status = func() (int, string) { return 200, programmeJSON }
	f.proofOn(map[string]string{setAccepted: "0,1,6"})
	f.summaryPostedNow()
	b := f.enableBoard()
	f.proof = func() (int, string) { return 500, "" }
	var out bytes.Buffer
	f.app.out = &out
	f.pass(100)
	if e := b.lastLive(); e.Description != "No alert firing.\nUnreadable: proof" {
		t.Errorf("%q", e.Description)
	}
}

func TestProofSettings(t *testing.T) {
	f := newFixture(t)
	f.setConfig(map[string]string{})
	if f.app.cfg.proofMaxS != 300 {
		t.Errorf("the default limit is 300 s: %d", f.app.cfg.proofMaxS)
	}
	env := func(v string) func(string) string {
		return func(n string) string {
			switch n {
			case "HOME":
				return f.home
			case setProofMaxAgeS:
				return v
			}
			return ""
		}
	}
	for _, bad := range []string{"0", "-1", "x", "1.5"} {
		if _, err := loadConfig(env(bad)); err == nil {
			t.Errorf("a limit of %q must be refused", bad)
		}
	}
}
