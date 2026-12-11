//go:build linux

package minerapp

import (
	"strings"
	"testing"
	"time"
)

func fine(now time.Time) dashInput {
	return dashInput{Now: now, Container: "running", WrittenAt: now.Add(-10 * time.Second), Registration: "registered",
		Presence: "proven", PresenceAt: now.Add(-10 * time.Minute).Unix(), HourlyRC: "0", HourlyAt: now.Add(-30 * time.Minute).Unix(),
		Judge: "off", Update: "current"}
}

func levelOf(cards []card, title string) card {
	for _, c := range cards {
		if c.Title == title {
			return c
		}
	}
	return card{}
}

// A card is green only for a reading that was made and is fine; a missing reading is "Not read", never a pass.
func TestDashboardCards(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		name  string
		title string
		edit  func(*dashInput)
		level string
		says  string
	}{
		{"all fine", "Miner container", func(in *dashInput) {}, levelOK, "Running"},
		{"container exited", "Miner container", func(in *dashInput) { in.Container = "exited" }, levelBad, "docker reports exited"},
		{"container unverified", "Miner container", func(in *dashInput) { in.Container = "" }, levelUnread, "could not be verified"},
		{"status written now", "Status report", func(in *dashInput) {}, levelOK, "90 seconds"},
		{"status stale", "Status report", func(in *dashInput) { in.WrittenAt = now.Add(-91 * time.Second) }, levelWarn, "Stale"},
		{"status ahead", "Status report", func(in *dashInput) { in.WrittenAt = now.Add(2 * time.Minute) }, levelWarn, "clock"},
		{"status missing", "Status report", func(in *dashInput) { in.WrittenAt = time.Time{} }, levelUnread, "no status report"},
		{"registered", "Registration", func(in *dashInput) {}, levelOK, "Registered"},
		{"registration pending", "Registration", func(in *dashInput) { in.Registration = "pending" }, levelWarn, "pending"},
		{"owner wait", "Registration", func(in *dashInput) { in.Registration, in.OwnerWait = "registered", true }, levelWarn, "owner wallet"},
		{"registration unread", "Registration", func(in *dashInput) { in.Registration = "" }, levelUnread, "not read"},
		{"presence proven", "Presence", func(in *dashInput) {}, levelOK, "last hour"},
		{"presence old", "Presence", func(in *dashInput) { in.PresenceAt = now.Add(-61 * time.Minute).Unix() }, levelWarn, "not checked"},
		{"presence no time", "Presence", func(in *dashInput) { in.PresenceAt = 0 }, levelWarn, "not checked"},
		{"presence failed", "Presence", func(in *dashInput) { in.Presence = "unreachable" }, levelWarn, "unreachable"},
		{"presence unread", "Presence", func(in *dashInput) { in.Presence = "" }, levelUnread, "No presence"},
		{"hourly healthy", "Hourly diagnostic", func(in *dashInput) {}, levelOK, "Every check passed"},
		{"hourly old", "Hourly diagnostic", func(in *dashInput) { in.HourlyAt = now.Add(-3 * time.Hour).Unix() }, levelWarn, "two hours"},
		{"hourly failed", "Hourly diagnostic", func(in *dashInput) { in.HourlyRC, in.HourlyKO = "1", "2" }, levelBad, "2 checks failed"},
		{"hourly failed one", "Hourly diagnostic", func(in *dashInput) { in.HourlyRC, in.HourlyKO = "1", "1" }, levelBad, "1 check failed"},
		{"hourly incomplete", "Hourly diagnostic", func(in *dashInput) { in.HourlyRC = "2" }, levelWarn, "could not be measured"},
		{"hourly unread", "Hourly diagnostic", func(in *dashInput) { in.HourlyRC = "" }, levelUnread, "No hourly"},
		{"judge off", "Judge", func(in *dashInput) {}, levelOK, "Off"},
		{"judge on, seat", "Judge", func(in *dashInput) { in.Judge, in.JudgeSeat = "on", "true" }, levelOK, "seat is declared"},
		{"judge on, no seat", "Judge", func(in *dashInput) { in.Judge, in.JudgeSeat = "on", "false" }, levelWarn, "no seat"},
		{"judge on, seat unread", "Judge", func(in *dashInput) { in.Judge = "on" }, levelUnread, "not read"},
		{"judge unread", "Judge", func(in *dashInput) { in.Judge = "" }, levelUnread, "not read"},
		{"update current", "Kit updates", func(in *dashInput) {}, levelOK, "Up to date"},
		{"update failed", "Kit updates", func(in *dashInput) { in.Update = "failed" }, levelBad, "did not install"},
		{"update unmeasured", "Kit updates", func(in *dashInput) { in.Update = "unmeasured" }, levelWarn, "incomplete"},
		{"update none", "Kit updates", func(in *dashInput) { in.Update = "" }, levelUnread, "No update"},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := fine(now)
			c.edit(&in)
			got := levelOf(dashboardCards(in), c.title)
			if got.Level != c.level || !strings.Contains(got.Text, c.says) || got.Word != levelWords[c.level] {
				t.Fatalf("%s = %+v; want level %s containing %q", c.title, got, c.level, c.says)
			}
		})
	}
	if n := len(dashboardCards(fine(now))); n != 7 {
		t.Fatalf("%d cards", n)
	}
}

// The status page carries the cards for the installed miner it reads, and a failed hourly check is red on it.
func TestStatusPageShowsTheCards(t *testing.T) {
	s := rig(t)
	body := exchange(s, "GET", "/?slot=1&view=status", "", "", "", nil).Body.String()
	for _, want := range []string{`class="card ok"`, "Miner container", "Running.", `class="card bad"`, "1 check failed", "Problem", "Kit updates"} {
		if !strings.Contains(body, want) {
			t.Fatalf("status page misses %q: %s", want, body)
		}
	}
	for _, view := range []string{"earnings", "logs", "updates", "stake"} {
		if b := exchange(s, "GET", "/?slot=1&view="+view, "", "", "", nil).Body.String(); strings.Contains(b, `aria-label="Miner summary"`) {
			t.Fatalf("%s carries the status cards", view)
		}
	}
}
