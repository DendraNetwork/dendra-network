//go:build linux

package minerapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// updateRecord writes what the kit leaves after a visit (deploy/mainnet-miner/update-schedule.sh::publish_visits).
func updateRecord(t *testing.T, root, schedule, proof, result, reason string, visit time.Time, misses int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "app-public"), 0755); err != nil {
		t.Fatal(err)
	}
	put(t, root, "app-public/kit-update.json", fmt.Sprintf(`{"schedule":%q,"proof":%q,"since":%d,"visit":%d,"at":%d,"result":%q,"reason":%q,"target":"v1.0.9","misses":%d}`,
		schedule, proof, visit.Unix(), visit.Unix(), visit.Unix(), result, reason, misses))
	put(t, root, "kit-update.last", "")
	if err := os.Chtimes(filepath.Join(root, "kit-update.last"), visit, visit); err != nil {
		t.Fatal(err)
	}
	put(t, root, "kit-update.result", "at="+visit.UTC().Format(time.RFC3339)+"\nresult="+result+"\ncandidate=v1.0.9\nreason="+reason+"\n")
}

func TestUpdateReading(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	for name, c := range map[string]struct {
		result string
		age    time.Duration
		misses int
		up     time.Duration
		state  string
		cause  string
	}{
		"a visit yesterday":                              {"current", day, 0, 9 * day, "healthy", ""},
		"no visit for two days":                          {"current", 2*day + time.Minute, 0, 9 * day, "failed", "overdue"},
		"a computer that has just started after a week":  {"current", 7 * day, 0, 5 * time.Minute, "", ""},
		"a release that did not install":                 {"failed", time.Hour, 0, day, "failed", "failed"},
		"a release held after it failed":                 {"waiting", time.Hour, 0, day, "failed", "failed"},
		"a judge's seat, once":                           {"refused", time.Hour, 1, day, "healthy", ""},
		"a changed file, visit after visit":              {"refused", time.Hour, 4, day, "failed", "stuck"},
		"a Docker that never answers, visit after visit": {"unmeasured", time.Hour, 6, day, "failed", "stuck"},
		"a newer release for a rig that updates by hand": {"available", time.Hour, 0, day, "healthy", ""},
	} {
		i := &installation{root: t.TempDir()}
		updateRecord(t, i.root, "cron", "ok", c.result, "", now.Add(-c.age), c.misses)
		if r := i.updateReading(now, c.up); r.State != c.state || r.Cause != c.cause {
			t.Errorf("%s: read %q %q, want %q %q", name, r.State, r.Cause, c.state, c.cause)
		}
	}
	// The date of the visit is on its file, even when the visit was cut before it published anything.
	i := &installation{root: t.TempDir()}
	updateRecord(t, i.root, "cron", "ok", "current", "", now.Add(-5*day), 0)
	if err := os.Chtimes(filepath.Join(i.root, "kit-update.last"), now, now); err != nil {
		t.Fatal(err)
	}
	if r := i.updateReading(now, 9*day); r.State != "healthy" {
		t.Errorf("a visit that has just started is not seen: %+v", r)
	}
	if r := (&installation{root: t.TempDir()}).updateReading(now, day); r.State != "" {
		t.Errorf("a kit of an earlier release gave a reading: %+v", r)
	}
}

func TestUpdatePageSaysWhatStopsIt(t *testing.T) {
	s := rig(t)
	read := func() string {
		s.install.monitor.invalidate()
		return exchange(s, "GET", "/?view=updates", "", "", "", nil).Body.String()
	}
	updateRecord(t, s.install.root, "cron", "ok", "updated", "", time.Now().Add(-time.Hour), 0)
	body := read()
	for _, want := range []string{"Every day, by cron", "the schedule ran a test visit"} {
		if !strings.Contains(body, want) {
			t.Errorf("a kit that updates itself: %q is missing", want)
		}
	}
	if strings.Contains(body, "Warning</dt>") {
		t.Error("a kit that updates itself carries a warning")
	}
	updateRecord(t, s.install.root, "cron", "signers", "none", "", time.Now().Add(-time.Hour), 0)
	if body := read(); !strings.Contains(body, "What the test found") || !strings.Contains(body, "The release signers are not the ones this kit recorded") {
		t.Error("the page keeps what the test visit found to itself")
	}
	updateRecord(t, s.install.root, "cron", "silent", "refused", "local_changes", time.Now().Add(-time.Hour), 5)
	body = read()
	for _, want := range []string{"Files of the kit were changed on this machine", "something on this machine stops them", "kit_update.sh --dir", "--verify-schedule"} {
		if !strings.Contains(body, want) {
			t.Errorf("a kit that is stopped: %q is missing", want)
		}
	}
	updateRecord(t, s.install.root, "none", "missing", "none", "", time.Now().Add(-72*time.Hour), 0)
	if body = read(); !strings.Contains(body, "Not scheduled") {
		t.Error("a kit without a schedule does not say so")
	}
	updateRecord(t, s.install.root, "package", "package", "available", "", time.Now(), 0)
	if body = read(); !strings.Contains(body, "Select it in the flight sheet") {
		t.Error("a rig does not name its flight sheet")
	}
	for _, c := range []struct{ update, level, text string }{
		{"overdue", levelBad, "No update visit has come for two days"},
		{"stuck", levelBad, "something on this machine stops them"},
		{"waiting", levelBad, "did not install"},
		{"available", levelWarn, "flight sheet"},
	} {
		cards := dashboardCards(dashInput{Now: time.Now(), Update: c.update})
		if last := cards[len(cards)-1]; last.Level != c.level || !strings.Contains(last.Text, c.text) {
			t.Errorf("%s: the front page says %+v", c.update, last)
		}
	}
}

// One alert when the updates stop, one when they come back, nothing in between.
func TestUpdateAlert(t *testing.T) {
	s := rig(t)
	put(t, s.install.root, ".env", "DENDRA_NETWORK=mainnet\n"+alertSetting+"=https://alerts.example/hook\n")
	var sent []alertEvent
	broken := false
	send := func(_ context.Context, _ string, e alertEvent) error {
		if broken {
			return errors.New("away")
		}
		if e.Check == kitUpdateCheck {
			sent = append(sent, e)
		}
		return nil
	}
	record := func(e alertEvent) {
		t.Helper()
		if err := s.recordAlert(context.Background(), "https://alerts.example/hook", target{Name: "kit"}, e, send); err != nil && !broken {
			t.Fatal(err)
		}
	}
	at := time.Now().Unix()
	event := func(state, cause string) alertEvent {
		at++
		return alertEvent{Check: kitUpdateCheck, State: state, Cause: cause, At: at}
	}
	record(event("healthy", ""))
	record(event("failed", "failed"))
	record(event("failed", "failed"))
	if len(sent) != 1 || !strings.Contains(sent[0].message(), "The last update did not install") {
		t.Fatalf("sent %+v, want one alert", sent)
	}
	broken = true
	record(event("healthy", ""))
	broken = false
	record(event("healthy", ""))
	if len(sent) != 2 || sent[1].message() != "The kit updates itself again." {
		t.Fatalf("sent %+v, want the return told once", sent)
	}
	// The round reads the kit before the cards.
	updateRecord(t, s.install.root, "cron", "ok", "failed", "start", time.Now(), 0)
	at -= 100
	if err := os.Remove(filepath.Join(s.access, "update-alert-state.json")); err != nil {
		t.Fatal(err)
	}
	s.checkAlerts(context.Background(), send)
	if len(sent) != 3 || sent[2].Cause != "failed" {
		t.Fatalf("a round of the alerts sent %+v", sent)
	}
}
