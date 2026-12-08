package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func planFixture(t *testing.T, plan int64) *fixture {
	t.Helper()
	f := newFixture(t)
	f.setConfig(map[string]string{setPlanHeight: strconv.FormatInt(plan, 10)})
	return f
}

func TestStopPlannedOnlyAtThePlanHeight(t *testing.T) {
	const plan = 5000
	now := time.Now()
	seen := now.Add(-time.Minute).Unix()
	for _, c := range []struct {
		name    string
		plan    int64
		read    bool
		height  int64
		planned bool
	}{
		{"no plan written", 0, true, 4999, false},
		{"standing at the plan height", plan, true, plan, true},
		{"still running below", plan, true, plan - 1, false},
		{"the chain passed the plan", plan, true, plan + 1, false},
		{"far above the plan", plan, true, plan + 700, false},
		{"height never read", plan, false, plan, false},
	} {
		a := app{cfg: config{planHeight: c.plan, planGraceH: 6}, now: func() time.Time { return now }}
		ok, why := a.stopPlanned(chainView{read: c.read, height: c.height, movedAt: seen})
		if ok != c.planned {
			t.Errorf("%s: planned=%v, want %v", c.name, ok, c.planned)
		}
		if ok != (why != "") {
			t.Errorf("%s: the words (%q) must be there exactly when the stop is planned", c.name, why)
		}
	}
}

func TestStopPlannedEndsAfterTheGrace(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	stood := now.Unix()
	a := app{cfg: config{planHeight: 5000, planGraceH: 6}, now: func() time.Time { return now }}
	view := chainView{read: true, height: 5000, movedAt: stood}
	now = now.Add(6*time.Hour - time.Second)
	if ok, _ := a.stopPlanned(view); !ok {
		t.Error("one second inside the grace the stop is still planned")
	}
	now = now.Add(time.Second)
	if ok, _ := a.stopPlanned(view); ok {
		t.Error("at the grace delay a chain still standing there is a failure, not a plan")
	}
	a.cfg.planGraceH = 2
	now = time.Unix(stood, 0).UTC().Add(2*time.Hour - time.Second)
	if ok, _ := a.stopPlanned(view); !ok {
		t.Error("the grace is a setting")
	}
	now = now.Add(time.Second)
	if ok, _ := a.stopPlanned(view); ok {
		t.Error("the grace of 2 h is over")
	}
}

func TestPlanSettingsAreRefusedWhenMalformed(t *testing.T) {
	home := t.TempDir()
	env := func(k, v string) func(string) string {
		return func(n string) string {
			switch n {
			case "HOME":
				return home
			case k:
				return v
			}
			return ""
		}
	}
	for _, h := range []string{"-1", "07", "x", "1.5", "+5", "99999999999999999999"} {
		if _, err := loadConfig(env(setPlanHeight, h)); err == nil {
			t.Errorf("a plan height of %q must be refused", h)
		}
	}
	for _, g := range []string{"0", "-2", "x"} {
		if _, err := loadConfig(env(setPlanGraceH, g)); err == nil {
			t.Errorf("a grace of %q must be refused", g)
		}
	}
	for _, h := range []string{"0", "1", "5000", "123456789012"} {
		if c, err := loadConfig(env(setPlanHeight, h)); err != nil || strconv.FormatInt(c.planHeight, 10) != h {
			t.Errorf("a plan height of %q must be read: %v", h, err)
		}
	}
	if c, err := loadConfig(env("X", "")); err != nil || c.planHeight != 0 || c.planGraceH != 6 {
		t.Errorf("defaults: no plan, grace 6 h: %+v %v", c, err)
	}
}

func TestViewOfReadsTheStateTheBlocksCheckUpdated(t *testing.T) {
	st := newState()
	if v := viewOf(&st); v.read {
		t.Error("a state that never saw a height holds nothing read")
	}
	st.Blocks = blockState{Height: 77, MovedAt: 1234, Seen: true}
	if v := viewOf(&st); !v.read || v.height != 77 || v.movedAt != 1234 {
		t.Errorf("%+v", v)
	}
}

func TestPlannedHaltGraceSurvivesMarkerRewrite(t *testing.T) {
	dir := t.TempDir()
	clock := time.Date(2026, 12, 7, 18, 30, 0, 0, time.UTC)
	a := app{cfg: config{mainnet: true, planHeight: 5000, planGraceH: 1, upgradeInfo: filepath.Join(dir, "upgrade-info.json")},
		now: func() time.Time { return clock }}
	st := newState()
	st.Blocks = blockState{Seen: true, Height: 4997, MovedAt: clock.Unix()}
	write := func(at time.Time) {
		t.Helper()
		if err := os.WriteFile(a.cfg.upgradeInfo, []byte(`{"name":"epoch-17-dispute-rewards","height":5000}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(a.cfg.upgradeInfo, at, at); err != nil {
			t.Fatal(err)
		}
	}
	write(clock)
	if ok, _ := a.stopPlanned(a.haltView(&st)); !ok {
		t.Fatal("the first marker did not establish the planned halt")
	}
	if err := saveState(dir, st); err != nil {
		t.Fatal(err)
	}
	reloaded, _, err := loadState(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	st = reloaded
	clock = clock.Add(time.Hour)
	write(clock)
	if ok, _ := a.stopPlanned(a.haltView(&st)); ok {
		t.Fatal("rewriting the marker extended the grace")
	}
}

func TestPlannedHaltRequiresConfiguredMarkerAtBoundary(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	a := app{cfg: config{mainnet: true, planHeight: 5000, planGraceH: 1,
		planName: "epoch-17-dispute-rewards", upgradeInfo: filepath.Join(dir, "marker")},
		now: func() time.Time { return now }}
	st := newState()
	st.Blocks = blockState{Seen: true, Height: 5000, MovedAt: now.Unix()}
	if ok, _ := a.stopPlanned(a.haltView(&st)); ok {
		t.Fatal("an outage at the preceding height was excused without the configured marker")
	}
	if err := os.WriteFile(a.cfg.upgradeInfo, []byte(`{"name":"unrelated-plan","height":5000}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(a.cfg.upgradeInfo, now, now); err != nil {
		t.Fatal(err)
	}
	if ok, _ := a.stopPlanned(a.haltView(&st)); ok {
		t.Fatal("an unrelated plan marker excused the outage")
	}
}

func TestHaltViewAtReportedBoundary(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	a := app{cfg: config{mainnet: true, planHeight: 5000, planGraceH: 1,
		planName: "epoch-17-dispute-rewards", upgradeInfo: filepath.Join(t.TempDir(), "marker")},
		now: func() time.Time { return now }}
	st := newState()
	firstSeen := now.Add(-time.Hour).Unix()
	st.Blocks = blockState{Seen: true, Height: 5000, MovedAt: firstSeen}
	write := func(marker string) {
		t.Helper()
		if err := os.WriteFile(a.cfg.upgradeInfo, []byte(marker), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(a.cfg.upgradeInfo, now, now); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"name":"epoch-17-dispute-rewards","height":4999}`)
	if v := a.haltView(&st); v.confirmedHalt || st.Halt != nil {
		t.Fatal("a marker for the wrong height confirmed the halt")
	}
	write(`{"name":"epoch-17-dispute-rewards","height":5000}`)
	v := a.haltView(&st)
	if !v.confirmedHalt || v.height != 5000 || v.movedAt != firstSeen {
		t.Fatalf("the halt must keep the first observation of the reported height: %+v", v)
	}
	if ok, _ := a.stopPlanned(v); ok {
		t.Fatal("a later marker extended the grace")
	}
	st.Blocks.Height++
	if v := a.haltView(&st); v.confirmedHalt || st.Halt != nil {
		t.Fatal("advancing past the halt must clear the saved halt")
	}
}

func TestPlannedHaltPausesPairGateOnly(t *testing.T) {
	now := time.Now()
	a := app{
		cfg: config{mainnet: true, planHeight: 5000, planGraceH: 1, readS: 1,
			services: []string{"dendra-node/gate", "dendra-relay/relay"}},
		now:    func() time.Time { return now },
		runCmd: func(context.Context, string, ...string) ([]byte, error) { return nil, nil },
	}
	results := a.checkServices(context.Background(), chainView{read: true, height: 5000, movedAt: now.Unix()})
	if len(results) != 2 || !results[0].res.paused || len(results[1].res.Findings) != 1 {
		t.Fatalf("the gate should pause and the unrelated relay should still alert: %+v", results)
	}
}
