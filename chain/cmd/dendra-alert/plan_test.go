package main

import (
	"strconv"
	"testing"
	"time"
)

// A stop the owner planned: exactly the block before the plan height, for the grace delay, never on an
// unread height.

func planFixture(t *testing.T, plan int64) *fixture {
	t.Helper()
	f := newFixture(t)
	f.setConfig(map[string]string{setPlanHeight: strconv.FormatInt(plan, 10)})
	return f
}

func TestStopPlannedOnlyAtTheBlockBeforeThePlan(t *testing.T) {
	const plan = 5000
	seen := func(f *fixture) int64 { return f.clock.Add(-time.Minute).Unix() }
	for _, c := range []struct {
		name    string
		plan    int64
		read    bool
		height  int64
		planned bool
	}{
		{"no plan written", 0, true, 4999, false},
		{"standing at plan-1", plan, true, plan - 1, true},
		{"still running below", plan, true, plan - 2, false},
		{"the chain passed the plan (upgraded)", plan, true, plan, false},
		{"far above the plan", plan, true, plan + 700, false},
		{"height not read this pass", plan, false, plan - 1, false},
	} {
		f := planFixture(t, c.plan)
		ok, why := f.app.stopPlanned(chainView{read: c.read, height: c.height, movedAt: seen(f)})
		if ok != c.planned {
			t.Errorf("%s: planned=%v, want %v", c.name, ok, c.planned)
		}
		if ok != (why != "") {
			t.Errorf("%s: the words (%q) must be there exactly when the stop is planned", c.name, why)
		}
	}
}

func TestStopPlannedEndsAfterTheGrace(t *testing.T) {
	f := planFixture(t, 5000)
	stood := f.clock.Unix()
	view := chainView{read: true, height: 4999, movedAt: stood}
	f.advance(6*time.Hour - time.Second)
	if ok, _ := f.app.stopPlanned(view); !ok {
		t.Error("one second inside the grace the stop is still planned")
	}
	f.advance(time.Second)
	if ok, _ := f.app.stopPlanned(view); ok {
		t.Error("at the grace delay a chain still standing there is a failure, not a plan")
	}
	f.setConfig(map[string]string{setPlanHeight: "5000", setPlanGraceH: "2"})
	f.clock = time.Unix(stood, 0).UTC().Add(2*time.Hour - time.Second)
	if ok, _ := f.app.stopPlanned(view); !ok {
		t.Error("the grace is a setting")
	}
	f.advance(time.Second)
	if ok, _ := f.app.stopPlanned(view); ok {
		t.Error("the grace of 2 h is over")
	}
}

func TestPlanSettingsAreRefusedWhenMalformed(t *testing.T) {
	f := newFixture(t)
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
