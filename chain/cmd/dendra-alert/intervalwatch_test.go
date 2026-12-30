package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/x/chaintime"
)

// The interval check sets the measured block interval beside the assumption of the parameters
// (chaintime.TargetBlockSeconds). It reports and never judges.

func blockAt(height string, t time.Time) string {
	return blockFor("dendra", height, t.Format(time.RFC3339Nano))
}

// chainEvery serves a chain whose latest block is at latest and whose blocks came sec seconds apart.
func (f *fixture) chainEvery(latest int64, sec float64) {
	tip := f.clock.Add(-12 * time.Second)
	const id = "dendra"
	f.rpc = func() (int, string) {
		return 200, statusFor(id, fmt.Sprint(latest), tip.Format(time.RFC3339Nano), false)
	}
	f.block = func(h string) (int, string) {
		n, err := strconv.ParseInt(h, 10, 64)
		if err != nil {
			return 400, "bad height"
		}
		at := tip.Add(-time.Duration(float64(latest-n) * sec * float64(time.Second)))
		return 200, blockFor(id, h, at.Format(time.RFC3339Nano))
	}
}

func TestIntervalReportsTheMeasureBesideTheAssumptionWithoutJudging(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.intervalOn(nil) // window of 600 blocks
	assumed := float64(chaintime.TargetBlockSeconds)
	for _, sec := range []float64{0.2, 1, 5, 50} {
		f.chainEvery(10000, sec)
		r := f.app.checkInterval(context.Background(), chainView{})
		if r.Err != nil || len(r.Findings) != 0 {
			t.Fatalf("%v s per block: the check reports and never fires: %+v", sec, r)
		}
		for _, want := range []string{
			fmt.Sprintf("%.2f s per block", sec), "over the last 600 blocks", "heights 9,400 to 10,000",
			fmt.Sprintf("assume %d s per block (chaintime.TargetBlockSeconds)", chaintime.TargetBlockSeconds),
			fmt.Sprintf("lasts %.2f times", sec/assumed),
		} {
			contains(t, fmt.Sprintf("note at %v s", sec), r.Note, want)
		}
		contains(t, "board line", r.fig.interval, fmt.Sprintf("x%.2f", sec/assumed))
		// a report carries no verdict
		for _, word := range []string{"slow", "fast", "late", "early", "drift", "too ", "wrong", "bad", "should", "must"} {
			if strings.Contains(strings.ToLower(r.Note), word) {
				t.Errorf("the note judges (%q): %q", word, r.Note)
			}
		}
	}
}

func TestIntervalWindowIsASettingAndAYoungChainIsMeasuredFromItsFirstBlock(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.intervalOn(map[string]string{setIntervalBlocks: "100"})
	f.chainEvery(10000, 2)
	r := f.app.checkInterval(context.Background(), chainView{})
	contains(t, "note", r.Note, "over the last 100 blocks (heights 9,900 to 10,000)")
	f.intervalOn(nil)
	f.chainEvery(50, 2)
	r = f.app.checkInterval(context.Background(), chainView{})
	contains(t, "note", r.Note, "over the last 49 blocks (heights 1 to 50)")
}

func TestIntervalUnreadableIsAnErrorNeverAMeasure(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.intervalOn(nil)
	good := func() { f.chainEvery(10000, 1) }
	tip := f.clock.Add(-12 * time.Second)
	for name, setup := range map[string]func(){
		"status fails":  func() { good(); f.rpc = func() (int, string) { return 500, "" } },
		"block 404":     func() { good(); f.block = func(string) (int, string) { return 404, "{}" } },
		"another block": func() { good(); f.block = func(string) (int, string) { return 200, blockAt("1", tip) } },
		"block time absent": func() {
			good()
			f.block = func(h string) (int, string) { return 200, `{"result":{"block":{"header":{"height":"` + h + `"}}}}` }
		},
		"block time text": func() {
			good()
			f.block = func(h string) (int, string) {
				return 200, `{"result":{"block":{"header":{"height":"` + h + `","time":"soon"}}}}`
			}
		},
		"no time between": func() {
			good()
			f.block = func(h string) (int, string) { return 200, blockAt(h, tip.Add(time.Hour)) }
		},
		"one block only": func() { f.chainEvery(1, 1) },
	} {
		setup()
		r := f.app.checkInterval(context.Background(), chainView{})
		if r.Err == nil || len(r.Findings) != 0 || r.fig.interval != "" {
			t.Errorf("%s must be an error and show no interval: %+v", name, r)
		}
	}
}

// At a stop the owner planned the node has exited: the interval is not measured, and the note says so.
func TestIntervalAtAPlannedStop(t *testing.T) {
	f := planFixture(t, 10001)
	f.healthy()
	f.intervalOn(map[string]string{setPlanHeight: "10001"})
	f.rpc = func() (int, string) { return 500, "" }
	view := chainView{read: true, height: 10001, movedAt: f.clock.Add(-time.Hour).Unix()}
	r := f.app.checkInterval(context.Background(), view)
	if r.Err != nil || len(r.Findings) != 0 || !strings.Contains(r.Note, "planned stop") || !strings.Contains(r.Note, "not measured") {
		t.Errorf("a node that exited at the planned stop: %+v", r)
	}
	view.movedAt = f.clock.Add(-7 * time.Hour).Unix()
	if r := f.app.checkInterval(context.Background(), view); r.Err == nil {
		t.Errorf("past the grace the same silence is an error: %+v", r)
	}
	// a window that holds the stop says that its downtime is in the mean
	f.chainEvery(10050, 1)
	view.movedAt = f.clock.Unix()
	r = f.app.checkInterval(context.Background(), view)
	contains(t, "note", r.Note, "holds the stop at the plan height 10001")
	f.intervalOn(map[string]string{setPlanHeight: "20000"})
	if r := f.app.checkInterval(context.Background(), view); strings.Contains(r.Note, "plan height") {
		t.Errorf("a plan outside the window is not mentioned: %q", r.Note)
	}
}

// Passes: an interval far from the assumption posts nothing; an unreadable one raises its unreadable alert.
func TestIntervalNeverPostsButUnreadableDoes(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.intervalOn(nil)
	f.chainEvery(10000, 50)
	for i := 0; i < 4; i++ {
		f.run()
		f.advance(5 * time.Minute)
		f.chainEvery(10000+int64(i)*6, 50) // keeps the height moving for the blocks check
	}
	if m := f.messages(); len(m) != 0 {
		t.Fatalf("a block interval fifty times the assumption posts nothing: %q", m)
	}
	f.block = func(string) (int, string) { return 404, "{}" }
	for i := 0; i < 3; i++ {
		f.advance(5 * time.Minute)
		f.chainEvery(10100+int64(i)*6, 50)
		f.block = func(string) (int, string) { return 404, "{}" }
		f.run()
	}
	if m := f.messages(); len(m) != 1 || !strings.Contains(m[0], "interval-unreadable") {
		t.Fatalf("three passes that could not measure raise the unreadable alert: %q", m)
	}
}

func TestBoardShowsTheIntervalOnlyWhenTheCheckRuns(t *testing.T) {
	f := newFixture(t)
	f.healthy()
	f.capacity = func() (int, string) { return 200, capacityJSON }

	f.intervalOn(nil)
	f.summaryPostedNow()
	b := f.enableBoard()
	f.chainEvery(1000, 5)
	f.pass(1000) // serves the node at height 1000, a block twelve seconds old
	e := b.lastLive()
	want := fmt.Sprintf("5.00 s per block over 600 blocks, assumed %d s (x%.2f)", chaintime.TargetBlockSeconds, 5/float64(chaintime.TargetBlockSeconds))
	if got := fieldValue(t, e, "Block interval"); got != want {
		t.Errorf("board field: %q, want %q", got, want)
	}
	f.setConfig(nil) // the fixture's default: the check is left out
	f.advance(5 * time.Minute)
	f.pass(1060)
	for _, fld := range b.lastLive().Fields {
		if fld.Name == "Block interval" {
			t.Errorf("a check left out shows nothing: %+v", fld)
		}
	}
}

func TestIntervalSettingIsRefusedWhenMalformed(t *testing.T) {
	f := newFixture(t)
	for _, bad := range []string{"0", "-5", "x", "2.5"} {
		env := func(n string) string {
			switch n {
			case "HOME":
				return f.home
			case setIntervalBlocks:
				return bad
			}
			return ""
		}
		if _, err := loadConfig(env); err == nil {
			t.Errorf("a window of %q must be refused", bad)
		}
	}
	f.setConfig(map[string]string{})
	if f.app.cfg.intervalBlocks != 600 {
		t.Errorf("the default window is 600 blocks: %d", f.app.cfg.intervalBlocks)
	}
}

func TestIntervalFixtureRejectsPartialHeight(t *testing.T) {
	f := newFixture(t)
	f.chainEvery(12, 5)
	if code, _ := f.block("11suffix"); code != 400 {
		t.Errorf("malformed fixture request returned %d", code)
	}
}
