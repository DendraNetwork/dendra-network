package main

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The watch on the Discord bot's container: what fires, what stays quiet, and what cannot be read.

func botFixture(t *testing.T, ps, inspect string) *fixture {
	t.Helper()
	f := newFixture(t)
	f.docker = map[string]string{"docker ps -a -q": ps, "docker inspect ": inspect}
	return f
}

func botInspect(status string, exit int, oom bool, restarts int) string {
	b := "false"
	if oom {
		b = "true"
	}
	return `[{"RestartCount":` + strconv.Itoa(restarts) + `,"State":{"Status":"` + status + `","ExitCode":` + strconv.Itoa(exit) + `,"OOMKilled":` + b + `}}]`
}

func TestBotNotDeployedIsQuiet(t *testing.T) {
	f := botFixture(t, "", "")
	r := f.app.checkBot(context.Background())
	if r.Err != nil || len(r.Findings) != 0 {
		t.Fatalf("no container, as before the deployment or after a down: %+v", r)
	}
	contains(t, "note", r.Note, "no container")
}

func TestBotRunningIsQuiet(t *testing.T) {
	f := botFixture(t, "abc\n", botInspect("running", 0, false, 2))
	r := f.app.checkBot(context.Background())
	if r.Err != nil || len(r.Findings) != 0 {
		t.Fatalf("running, two restarts: %+v", r)
	}
	contains(t, "note", r.Note, "running")
	contains(t, "note", r.Note, "2 restart")
}

func TestBotNotRunningFires(t *testing.T) {
	for _, status := range []string{"exited", "dead", "restarting", "paused", "created", "removing"} {
		f := botFixture(t, "abc\n", botInspect(status, 1, false, 5))
		r := f.app.checkBot(context.Background())
		if r.Err != nil || len(r.Findings) != 1 || r.Findings[0].Key != "bot-down" {
			t.Errorf("%s: %+v", status, r)
			continue
		}
		contains(t, "text", r.Findings[0].Text, status)
		contains(t, "text", r.Findings[0].Text, "exit code 1")
		contains(t, "text", r.Findings[0].Text, "5 restarts")
		contains(t, "text", r.Findings[0].Text, "filter")
		contains(t, "read", r.Findings[0].Read, "dendra-bot")
	}
}

func TestBotKilledForMemorySaysSo(t *testing.T) {
	f := botFixture(t, "abc\n", botInspect("exited", 9, true, 5))
	r := f.app.checkBot(context.Background())
	if len(r.Findings) != 1 {
		t.Fatalf("%+v", r)
	}
	contains(t, "text", r.Findings[0].Text, "out of memory")
	g := botFixture(t, "abc\n", botInspect("exited", 1, false, 0))
	r = g.app.checkBot(context.Background())
	if strings.Contains(r.Findings[0].Text, "out of memory") {
		t.Errorf("no memory kill here: %s", r.Findings[0].Text)
	}
}

// Docker restarts the bot for as long as it stops: the first message comes at the third restart, then one each time the
// count doubles. A loop must not post at every reading, nor fall silent after its first message.
func TestBotRestartsFireAtThreeThenAtEachDoubling(t *testing.T) {
	for restarts, fires := range map[int]bool{0: false, 2: false, 3: true, 4: true, 100: true} {
		f := botFixture(t, "abc\n", botInspect("running", 0, false, restarts))
		r := f.app.checkBot(context.Background())
		if fires != (len(r.Findings) == 1) {
			t.Errorf("%d restarts: %+v", restarts, r)
			continue
		}
		if fires && (r.Findings[0].Key != "bot-restarts" || !strings.Contains(r.Findings[0].Text, strconv.Itoa(restarts))) {
			t.Errorf("%d restarts: %+v", restarts, r.Findings[0])
		}
		// Docker counts from zero again after a start by hand, on the same container: the count is a floor.
		if fires && !strings.Contains(r.Findings[0].Text, "at least "+strconv.Itoa(restarts)+" times") {
			t.Errorf("%d restarts, the text does not say that the count is a floor: %q", restarts, r.Findings[0].Text)
		}
	}
	messages, last := []int{}, ""
	for restarts := 3; restarts <= 30; restarts++ {
		r := botFixture(t, "abc\n", botInspect("running", 0, false, restarts)).app.checkBot(context.Background())
		if len(r.Findings) != 1 {
			t.Fatalf("%d restarts: %+v", restarts, r)
		}
		if r.Findings[0].Fingerprint != last {
			messages, last = append(messages, restarts), r.Findings[0].Fingerprint
		}
	}
	if want := []int{3, 6, 12, 24}; !slices.Equal(messages, want) {
		t.Errorf("new messages at %v restarts, want %v", messages, want)
	}
}

func TestBotHealthFires(t *testing.T) {
	withHealth := func(status string) string {
		return `[{"RestartCount":0,"State":{"Status":"running","ExitCode":0,"OOMKilled":false,"Health":{"Status":"` + status + `"}}}]`
	}
	f := botFixture(t, "abc\n", withHealth("unhealthy"))
	r := f.app.checkBot(context.Background())
	if len(r.Findings) != 1 || r.Findings[0].Key != "bot-unhealthy" {
		t.Fatalf("%+v", r)
	}
	contains(t, "text", r.Findings[0].Text, "filter")
	for _, status := range []string{"healthy", "starting"} {
		g := botFixture(t, "abc\n", withHealth(status))
		if r := g.app.checkBot(context.Background()); r.Err != nil || len(r.Findings) != 0 {
			t.Errorf("%s: %+v", status, r)
		}
	}
}

// What cannot be read is unknown, never a healthy bot.
func TestBotUnreadableIsAnError(t *testing.T) {
	cases := map[string][2]string{
		"ps fails":         {"ERR:no docker", ""},
		"two containers":   {"a\nb\n", botInspect("running", 0, false, 0)},
		"inspect fails":    {"a\n", "ERR:gone"},
		"not json":         {"a\n", "nope"},
		"empty":            {"a\n", "[]"},
		"two":              {"a\n", "[{},{}]"},
		"no state":         {"a\n", `[{"RestartCount":0}]`},
		"no status":        {"a\n", `[{"RestartCount":0,"State":{"ExitCode":0,"OOMKilled":false}}]`},
		"no exit code":     {"a\n", `[{"RestartCount":0,"State":{"Status":"running","OOMKilled":false}}]`},
		"no oom flag":      {"a\n", `[{"RestartCount":0,"State":{"Status":"running","ExitCode":0}}]`},
		"no restart count": {"a\n", `[{"State":{"Status":"running","ExitCode":0,"OOMKilled":false}}]`},
	}
	for name, c := range cases {
		f := botFixture(t, c[0], c[1])
		r := f.app.checkBot(context.Background())
		if r.Err == nil || len(r.Findings) != 0 {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

// A status the daemon writes goes through clean, like every value in a message.
func TestBotStatusIsCleaned(t *testing.T) {
	f := botFixture(t, "a\n", botInspect("exi\\nted", 1, false, 0))
	r := f.app.checkBot(context.Background())
	if len(r.Findings) != 1 {
		t.Fatalf("%+v", r)
	}
	if strings.Contains(r.Findings[0].Text, "\n") {
		t.Errorf("text %q", r.Findings[0].Text)
	}
}

func TestBotCheckUsesItsOwnProjectAndService(t *testing.T) {
	f := newFixture(t)
	var seen []string
	f.app.runCmd = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		seen = append(seen, name+" "+strings.Join(args, " "))
		return nil, nil
	}
	f.app.checkBot(context.Background())
	if len(seen) != 1 {
		t.Fatalf("commands %q", seen)
	}
	contains(t, "command", seen[0], "-a")
	contains(t, "command", seen[0], "label=com.docker.compose.project=dendra-bot")
	contains(t, "command", seen[0], "label=com.docker.compose.service=bot")
	f.setConfig(map[string]string{setBotProject: "other", setBotService: "svc"})
	seen = nil
	f.app.checkBot(context.Background())
	contains(t, "command", seen[0], "project=other")
	contains(t, "command", seen[0], "service=svc")
	f.setConfig(map[string]string{setBotProject: ""})
	if f.app.cfg.botProject != "dendra-bot" {
		t.Errorf("an empty setting takes the default: %q", f.app.cfg.botProject)
	}
}

// A whole pass: the message goes out once, and a return to normal resolves it.
func TestBotDownReachesTheOwnerAndResolves(t *testing.T) {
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
	withBot := func(i string) { ps, inspect = "botid\n", i }
	withBot(botInspect("exited", 1, false, 5))
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "Discord bot") {
		t.Fatalf("messages %q", m)
	}
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 1 {
		t.Fatalf("the same alert twice within the reminder time: %q", m)
	}
	withBot(botInspect("running", 0, false, 0))
	f.advance(5 * time.Minute)
	f.run()
	if m := f.messages(); len(m) != 2 {
		t.Fatalf("no resolution: %q", m)
	}
}

func TestBotCheckCanBeSkipped(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.setConfig(map[string]string{setSkip: "bot"})
	s := newState()
	st := &s
	for _, r := range f.app.evaluate(context.Background(), st) {
		if r.name == "bot" {
			t.Fatal("a skipped check ran")
		}
	}
	f.setConfig(map[string]string{})
	found := false
	for _, r := range f.app.evaluate(context.Background(), st) {
		found = found || r.name == "bot"
	}
	if !found {
		t.Fatal("the check does not run by default")
	}
}
