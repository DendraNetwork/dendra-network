//go:build linux

package minerapp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNoVisitAndNoFalseRecovery(t *testing.T) {
	s := rig(t)
	i := &s.install
	now := time.Now()
	put(t, i.root, ".env", "DENDRA_NETWORK=mainnet\nDENDRA_AUTO_UPDATE=0\nDENDRA_RENTED_HOST=1\n")
	page := func() string { return exchange(s, "GET", "/?view=updates", "", "", "", nil).Body.String() }
	if body := page(); strings.Contains(body, ">Off<") || strings.Contains(body, "Rig management package") {
		t.Error("an old switch or the host type decided the schedule")
	}
	updateRecord(t, i.root, "cron", "ok", "none", "", now.Add(-49*time.Hour), 0)
	for _, file := range []string{"kit-update.result", "kit-update.last"} {
		if err := os.Remove(filepath.Join(i.root, file)); err != nil {
			t.Fatal(err)
		}
	}
	put(t, i.root, "app-public/kit-update.json", fmt.Sprintf(`{"schedule":"cron","proof":"ok","since":%d,"result":"none"}`, now.Add(-49*time.Hour).Unix()))
	if i.updateReading(now, time.Minute).State != "" {
		t.Error("lost the startup grace period")
	}
	reading := i.updateReading(now, 2*time.Hour)
	if reading.Cause != "overdue" {
		t.Fatal(reading)
	}
	if uptime() >= time.Hour {
		cards := dashboardCards(dashInput{Now: now, Update: i.updateResult()})
		card := cards[len(cards)-1]
		if card.Level != levelBad || card.Text != reading.message() || !strings.Contains(page(), reading.message()) {
			t.Errorf("first visit missing: card %+v, alert %+v", card, reading)
		}
	}
	var sent []string
	send := func(_ context.Context, _ string, e alertEvent) error { sent = append(sent, e.message()); return nil }
	for n, result := range []string{"failed", "skipped", "unmeasured", "checked", "refused", "none", "current"} {
		at := now.Add(time.Duration(n) * time.Second)
		reason := ""
		if n == 0 {
			reason = "rollback"
		}
		updateRecord(t, i.root, "cron", "ok", result, reason, at, 0)
		event := i.updateReading(at, time.Hour)
		if err := s.recordAlert(context.Background(), "https://alerts.example/hook", target{Name: "kit"}, event, send); err != nil {
			t.Fatal(err)
		}
		if n == 0 && (strings.Contains(event.message(), "works on") || strings.Contains(page(), "works on")) {
			t.Error("the rollback is unconfirmed")
		}
		if result != "current" && len(sent) != 1 {
			t.Errorf("%s cleared a failure: %v", result, sent)
		}
	}
	if len(sent) != 2 {
		t.Errorf("expected a single recovery: %v", sent)
	}
	updateRecord(t, i.root, "cron", "silent", "current", "", now, 0)
	if strings.Contains(page(), "Up to date") {
		t.Error("the page treats an unproved schedule as current")
	}
	updateRecord(t, i.root, "cron", "ok", "current", "", now, 0)
	put(t, i.root, "kit-update.result", "at="+now.UTC().Format(time.RFC3339)+"\nresult=current\ncandidate=v1.0.8\n")
	if event := i.updateReading(now, time.Hour); event.At != 0 || i.updateResult() == "current" {
		t.Error("two different releases were treated as the same successful visit")
	}
	put(t, i.root, "kit-update.result", "result=failed\nreason=rollback\n")
	if i.updateResult() == "current" || strings.Contains(page(), "Up to date") {
		t.Error("an older publication hid the failed rollback")
	}
	for _, result := range []string{"none", "checked", "unmeasured", "skipped"} {
		cards := dashboardCards(dashInput{Now: now, Update: result})
		if cards[len(cards)-1].Level == levelOK {
			t.Errorf("green with %s", result)
		}
	}
}

func TestVotedKitOnCardAndAlert(t *testing.T) {
	s := sampleRig(t, 1, false)
	root := s.install.root
	put(t, root, ".env", "DENDRA_NETWORK=mainnet\nDENDRA_MINER_ID=atlas-g0\n"+alertSetting+"=https://alerts.example/hook\n")
	now := time.Now()
	put(t, root, "status", fmt.Sprintf(`{"schema":1,"written_at":%q,"blocks":{"identity":{"id":"atlas-g0"},"kit":{"version":12,"vote":{"at":%d,"height":99,"min_kit_version":0,"next_min_kit_version":13,"next_min_kit_version_height":100}}}}`, now.Format(time.RFC3339), now.Unix()))
	var sent []string
	send := func(_ context.Context, _ string, e alertEvent) error { sent = append(sent, e.message()); return nil }
	s.checkAlerts(context.Background(), send)
	s.checkAlerts(context.Background(), send)
	for _, view := range []string{"status", "updates"} {
		body := exchange(s, "GET", "/?view="+view, "", "", "", nil).Body.String()
		if !strings.Contains(body, "kit 13 at block 100") || !strings.Contains(body, "1 block left") {
			t.Errorf("%s has no advance notice", view)
		}
	}
	if len(sent) != 1 || !strings.Contains(sent[0], "kit 13 at block 100") || !strings.Contains(sent[0], "1 block left") {
		t.Errorf("wanted one advance notice: %v", sent)
	}
}
