package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The bot check after the bot is reinstalled on the host (DENDRA_ALERT_BOT_EXPECTED=1): the bot must be there, and
// must be watchable.

func botHealthy(status string, restarts int) string {
	return `[{"RestartCount":` + string(rune('0'+restarts)) + `,"State":{"Status":"running","ExitCode":0,"OOMKilled":false,"Health":{"Status":"` + status + `"}}}]`
}

func expectBot(f *fixture) {
	f.t.Helper()
	f.setConfig(map[string]string{setBotExpected: "1", setSkip: "proof,interval"})
}

func TestBotExpectedAndMissingFires(t *testing.T) {
	f := botFixture(t, "", "")
	if r := f.app.checkBot(context.Background()); r.Err != nil || len(r.Findings) != 0 {
		t.Fatalf("without the setting, no container is quiet: %+v", r)
	}
	expectBot(f)
	r := f.app.checkBot(context.Background())
	if r.Err != nil || len(r.Findings) != 1 || r.Findings[0].Key != "bot-missing" {
		t.Fatalf("a bot that must be there and is not: %+v", r)
	}
	for _, want := range []string{"expected on this host", "DENDRA_ALERT_BOT_EXPECTED=1", "service bot of project dendra-bot", "filter"} {
		contains(t, "text", r.Findings[0].Text, want)
	}
	contains(t, "read", r.Findings[0].Read, "dendra-bot")
	// the names it was told, not the defaults
	f.setConfig(map[string]string{setBotExpected: "1", setBotProject: "other", setBotService: "svc", setSkip: "proof,interval"})
	r = f.app.checkBot(context.Background())
	contains(t, "text", r.Findings[0].Text, "service svc of project other")
}

func TestBotExpectedAndRunningBlindFires(t *testing.T) {
	noHealth := botInspect("running", 0, false, 0)
	emptyHealth := botHealthy("", 0)
	f := botFixture(t, "abc\n", noHealth)
	if r := f.app.checkBot(context.Background()); r.Err != nil || len(r.Findings) != 0 {
		t.Fatalf("without the setting a running bot with no health check is quiet, as before: %+v", r)
	}
	for name, inspect := range map[string]string{"no health section": noHealth, "health with no status": emptyHealth} {
		g := botFixture(t, "abc\n", inspect)
		expectBot(g)
		r := g.app.checkBot(context.Background())
		if r.Err != nil || len(r.Findings) != 1 || r.Findings[0].Key != "bot-blind" {
			t.Errorf("%s: %+v", name, r)
			continue
		}
		contains(t, name, r.Findings[0].Text, "no health check")
		contains(t, name, r.Findings[0].Text, "Discord connection")
	}
	for _, status := range []string{"healthy", "starting"} {
		g := botFixture(t, "abc\n", botHealthy(status, 0))
		expectBot(g)
		if r := g.app.checkBot(context.Background()); r.Err != nil || len(r.Findings) != 0 {
			t.Errorf("%s with a health check: %+v", status, r)
		}
	}
	// an unhealthy bot says so, and is not called blind
	g := botFixture(t, "abc\n", botHealthy("unhealthy", 0))
	expectBot(g)
	if r := g.app.checkBot(context.Background()); len(r.Findings) != 1 || r.Findings[0].Key != "bot-unhealthy" {
		t.Errorf("%+v", r)
	}
}

// Blind and restarting are two findings, each with its own key.
func TestBotExpectedBlindAndRestarting(t *testing.T) {
	f := botFixture(t, "abc\n", botInspect("running", 0, false, 4))
	expectBot(f)
	r := f.app.checkBot(context.Background())
	if len(r.Findings) != 2 || r.Findings[0].Key != "bot-blind" || r.Findings[1].Key != "bot-restarts" {
		t.Fatalf("%+v", r)
	}
}

// A whole pass: after the reinstallation the owner turns the setting on; a bot that is not there reaches the owner,
// and a bot that is there with its health check ends it.
func TestBotExpectedReachesTheOwnerAfterReinstallation(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	chain := f.app.runCmd
	var ps, inspect string
	f.app.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch key := strings.Join(args, " "); {
		case strings.Contains(key, "project=dendra-bot"):
			return []byte(ps), nil
		case key == "inspect botid":
			return []byte(inspect), nil
		}
		return chain(ctx, name, args...)
	}
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 0 {
		t.Fatalf("before the bot is expected, its absence says nothing: %q", m)
	}
	f.setConfig(map[string]string{setBotExpected: "1", setSkip: "proof,interval"})
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "firing bot-missing") {
		t.Fatalf("the bot must be there: %q", m)
	}
	ps, inspect = "botid\n", botHealthy("healthy", 0)
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 2 || !strings.Contains(m[1], "resolved bot-missing") {
		t.Fatalf("the bot back with its health check ends it: %q", m)
	}
}

func TestBotExpectedSettingIsStrict(t *testing.T) {
	f := newFixture(t)
	env := func(v string) func(string) string {
		return func(n string) string {
			switch n {
			case "HOME":
				return f.home
			case setBotExpected:
				return v
			}
			return ""
		}
	}
	for v, want := range map[string]bool{"": false, "0": false, "1": true} {
		c, err := loadConfig(env(v))
		if err != nil || c.botExpected != want {
			t.Errorf("%q: %v %v", v, c.botExpected, err)
		}
	}
	for _, bad := range []string{"true", "yes", "2", "-1", " 1", "on"} {
		if _, err := loadConfig(env(bad)); err == nil {
			t.Errorf("%q must be refused: only 0 or 1", bad)
		}
	}
}
