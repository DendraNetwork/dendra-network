package workmodel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hw"
)

func TestDailyCardBudget(t *testing.T) {
	dir := t.TempDir()
	day := time.Unix(86400*20000, 0)
	uuid := "GPU-11111111-2222-3333-4444-555555555555"
	total := int64(50000)
	sample := func(offset int, free string, fresh bool, want string) {
		t.Helper()
		at := day.Add(time.Duration(offset) * 24 * time.Hour)
		row := uuid + " 50000 " + free
		d := hw.Detail{At: at.Unix(), CardsState: "read", Cards: []hw.Card{{Fingerprint: hw.Fingerprint(uuid), Numbers: map[string]*int64{"memory_total_mb": &total}}}}
		if err := hw.Write(dir, d); err != nil {
			t.Fatal(err)
		}
		if err := Record(dir, d); err != nil {
			t.Fatal(err)
		}
		got, err := UpdateBudget(dir, strings.NewReader(row), fresh, at, "")
		if err != nil || got.Model != want || Read(dir, "", at).Model != want {
			t.Fatalf("day %d: %+v %v, daemon %+v", offset, got, err, Read(dir, "", at))
		}
	}
	sample(0, "11000", false, "text-48gb")
	sample(0, "11000", false, "text-48gb")
	sample(1, "11000", false, "text-12gb")
	sample(2, "50000", false, "text-12gb")
	sample(4, "50000", false, "text-12gb")
	sample(5, "?", false, "text-12gb")
	sample(6, "50000", false, "text-12gb")
	sample(7, "50000", false, "text-48gb")
	dir = t.TempDir()
	sample(0, "7000", true, "text-8gb")
	receipt := string(readFile(dir, pullFile))
	if err := os.WriteFile(filepath.Join(dir, pullFile), []byte(strings.Replace(receipt, "text-8gb", "text-48gb", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if d := Read(dir, "", day); d.Refusal("text-48gb", "text-48gb") == "" {
		t.Fatal("edited selection opened a higher class")
	}
	if err := os.WriteFile(filepath.Join(dir, pullFile), []byte(receipt), 0600); err != nil {
		t.Fatal(err)
	}
	sample(1, "5000", false, "text-8gb")
	sample(2, "5000", false, "")
	dir = t.TempDir()
	for _, id := range []string{"text-48gb", "text-12gb"} {
		d, err := UpdateBudget(dir, strings.NewReader(uuid+" ? ?"), false, day, id)
		if id == "text-48gb" && err == nil || id == "text-12gb" && (err != nil || d.Model != id || d.State != "unread") {
			t.Fatal(d, err)
		}
	}
	raw, err := os.ReadFile("../../../../../deploy/hw_probe.sh")
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range classes {
		// The budget of the class is the last column of a row of the probe's MODEL_BUDGET: tier|weights|budget.
		if !strings.Contains(string(raw), fmt.Sprintf("|%d%c", c.need, 10)) {
			t.Fatal(i, c)
		}
	}
}

func TestLastVerifiedCard(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(86400*20000, 0)
	card := "GPU-11111111-2222-3333-4444-555555555555"
	row := card + " 50000 20000"
	const model = "text-24gb"
	check := func(at time.Time, id string, want bool) {
		t.Helper()
		d := Read(dir, "", at)
		if (d.Refusal(id, id) == "") != want {
			t.Fatalf("%s at %s: %+v", id, at.Sub(now), d)
		}
	}
	check(now, "text-8gb", false)
	if _, err := UpdateBudget(dir, strings.NewReader(row), true, now, ""); err != nil {
		t.Fatal(err)
	}
	check(now.Add(24*time.Hour), model, true)
	// A silent reader never cuts work, whatever the age of the last numeric sample; it never allows a larger class.
	check(now.Add(24*time.Hour+time.Second), model, true)
	check(now.Add(24*time.Hour+time.Second), "text-48gb", false)
	check(now, "text-8gb", false)
	check(now, "text-48gb", false)
	total := int64(50000)
	second := "GPU-22222222-2222-3333-4444-555555555555"
	cards := []hw.Card{}
	for _, id := range []string{card, second} {
		cards = append(cards, hw.Card{Fingerprint: hw.Fingerprint(id), Numbers: map[string]*int64{"memory_total_mb": &total}})
	}
	d := hw.Detail{At: now.Unix(), CardsState: "read", Cards: cards}
	if err := hw.Write(dir, d); err != nil {
		t.Fatal(err)
	}
	if err := Record(dir, d); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	if err := Record(empty, d); err != nil {
		t.Fatal(err)
	}
	if unverified, _ := UpdateBudget(empty, strings.NewReader(card+" ? ?"), false, now, "text-8gb"); unverified.Model == "text-48gb" {
		t.Fatal("an old total authorized a larger pull without a verified budget")
	}
	check(now, model, true)
	got, err := UpdateBudget(dir, strings.NewReader(row+"\n"+second+" ? ?"), false, now, model)
	if err != nil || got.Model != model {
		t.Fatalf("added card: %+v %v", got, err)
	}
	check(now, model, true)
}

// One miner for several cards keeps its model while another program fills the other cards, and stops when they are all full.
func TestBusyCardBesideAFreeOne(t *testing.T) {
	dir := t.TempDir()
	day := time.Unix(86400*20000, 0)
	free, busy := "GPU-11111111-2222-3333-4444-555555555555 8192 7900", "GPU-66666666-7777-8888-9999-000000000000 8192 512"
	for offset, rows := range []string{free + "\n" + busy, busy + "\n" + free, busy + "\n" + free} {
		d, err := UpdateBudget(dir, strings.NewReader(rows), offset == 0, day.Add(time.Duration(offset)*24*time.Hour), "")
		if err != nil || d.Model != "text-8gb" {
			t.Fatalf("day %d with one card free: %+v %v", offset, d, err)
		}
	}
	full := strings.Replace(free, "7900", "512", 1) + "\n" + busy
	var d Decision
	for offset := 3; offset < 5; offset++ {
		var err error
		if d, err = UpdateBudget(dir, strings.NewReader(full), false, day.Add(time.Duration(offset)*24*time.Hour), ""); err != nil {
			t.Fatal(err)
		}
	}
	if d.Model != "" {
		t.Fatalf("two days with every card full: %+v", d)
	}
}

// The larger card can have more free memory than the smaller one has in total. The budget must still be one that is read back.
func TestFreeLargeCardBesideASmallOne(t *testing.T) {
	dir := t.TempDir()
	day := time.Unix(86400*20000, 0)
	large, small := "GPU-11111111-2222-3333-4444-555555555555", "GPU-66666666-7777-8888-9999-000000000000"
	for offset := range 4 {
		now := day.Add(time.Duration(offset) * 24 * time.Hour)
		rows := large + " 24576 24100\n" + small + " 8192 7900"
		d, err := UpdateBudget(dir, strings.NewReader(rows), offset == 0, now, "")
		if err != nil || d.Model != "text-8gb" {
			t.Fatalf("day %d: %+v %v", offset, d, err)
		}
		if b, _, choice, ok := readBudget(dir); !ok || choice != d.Model {
			t.Fatalf("day %d: the budget is not read back: %+v %q %v", offset, b, choice, ok)
		}
	}
}

func TestFirstBusyCardRecovers(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(86400*20000, 0)
	row := "GPU-11111111-2222-3333-4444-555555555555 50000 "
	for i, s := range []struct{ free, want string }{{"5000", ""}, {"?", ""}, {"20000", "text-24gb"}} {
		d, err := UpdateBudget(dir, strings.NewReader(row+s.free), i == 0, now.Add(time.Duration(i)*24*time.Hour), "")
		if err != nil || d.Model != s.want {
			t.Fatalf("day %d: %+v %v", i, d, err)
		}
	}
}

func TestClockCorrectionKeepsInstalledBudget(t *testing.T) {
	dir := t.TempDir()
	at := time.Unix(86400*20000+3600, 0)
	const row = "GPU-11111111-2222-3333-4444-555555555555 24085 "
	for _, test := range []struct {
		offset time.Duration
		free   string
	}{{0, "7500"}, {-time.Hour, "?"}, {24 * time.Hour, "?"}} {
		now := at.Add(test.offset)
		total := int64(24085)
		detail := hw.Detail{At: now.Unix(), CardsState: "read", Cards: []hw.Card{{Fingerprint: hw.Fingerprint(strings.Fields(row)[0]), Numbers: map[string]*int64{"memory_total_mb": &total}}}}
		if err := hw.Write(dir, detail); err != nil {
			t.Fatal(err)
		}
		if err := Record(dir, detail); err != nil {
			t.Fatal(err)
		}
		d, err := UpdateBudget(dir, strings.NewReader(row+test.free), test.offset == 0, now, "")
		if err != nil || d.Model != "text-8gb" || Read(dir, "", now).Refusal(d.Model, d.Model) != "" {
			t.Fatalf("after %v: %+v, %v", test.offset, d, err)
		}
	}
}

func TestUnknownFreeMemoryKeepsInstalledModel(t *testing.T) {
	const card = "GPU-11111111-2222-3333-4444-555555555555"
	const model = "text-24gb"
	now := time.Unix(86400*20000, 0)
	for _, reader := range []string{"silent", "no_toolkit", "timeout"} {
		t.Run(reader, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := UpdateBudget(dir, strings.NewReader(card+" 24085 ?"), true, now, ""); err != nil {
				t.Fatal(err)
			}
			check := func(at time.Time, want bool) {
				t.Helper()
				d := Read(dir, "", at)
				if (d.Refusal(model, model) == "") != want || d.Refusal("text-48gb", "text-48gb") == "" {
					t.Fatal(d)
				}
			}
			if reader == "silent" {
				check(now.Add(72*time.Hour), true)
				return
			}
			total := int64(24085)
			write := func(d hw.Detail) {
				t.Helper()
				if err := hw.Write(dir, d); err != nil {
					t.Fatal(err)
				}
				if err := Record(dir, d); err != nil {
					t.Fatal(err)
				}
			}
			if reader == "no_toolkit" {
				write(hw.Detail{At: now.Unix(), CardsState: "not_read", CardsReason: reader})
				check(now, true)
				return
			}
			write(hw.Detail{At: now.Unix(), CardsState: "read", Cards: []hw.Card{{Fingerprint: hw.Fingerprint(card), Numbers: map[string]*int64{"memory_total_mb": &total}}}})
			nowFailed := now.Add(5 * time.Minute)
			write(hw.Detail{At: nowFailed.Unix(), CardsState: "not_read", CardsReason: "timeout"})
			check(nowFailed, true)
			check(now.Add(15*time.Minute), false)
			write(hw.Detail{At: nowFailed.Unix(), CardsState: "read", Cards: []hw.Card{{Fingerprint: hw.Fingerprint("replacement"), Numbers: map[string]*int64{"memory_total_mb": &total}}}})
			check(nowFailed, false)
		})
	}
}

// One failed hardware read never cuts work, whatever the age of the last numeric sample: the installed model
// stays allowed and a larger one never is.
func TestFailedReadKeepsInstalledModelAfterStaleSample(t *testing.T) {
	const card = "GPU-11111111-2222-3333-4444-555555555555"
	for _, c := range []struct {
		total int64
		free  string
		model string
		more  string
	}{{24085, "23000", "text-24gb", "text-48gb"}, {8029, "7900", "text-8gb", "text-12gb"}, {12043, "11900", "text-12gb", "text-24gb"}} {
		for _, age := range []time.Duration{23 * time.Hour, 25 * time.Hour, 72 * time.Hour} {
			t.Run(fmt.Sprintf("%s+%v", c.model, age), func(t *testing.T) {
				dir := t.TempDir()
				now := time.Unix(86400*20000+3*3600, 0)
				if _, err := UpdateBudget(dir, strings.NewReader(fmt.Sprintf("%s %d %s", card, c.total, c.free)), true, now, ""); err != nil {
					t.Fatal(err)
				}
				write := func(d hw.Detail) {
					t.Helper()
					if err := hw.Write(dir, d); err != nil {
						t.Fatal(err)
					}
					if err := Record(dir, d); err != nil {
						t.Fatal(err)
					}
				}
				total := c.total
				at := now.Add(age)
				// The card was read five minutes ago; the reader fails now.
				write(hw.Detail{At: at.Add(-5 * time.Minute).Unix(), CardsState: "read", Cards: []hw.Card{{Fingerprint: hw.Fingerprint(card), Numbers: map[string]*int64{"memory_total_mb": &total}}}})
				write(hw.Detail{At: at.Unix(), CardsState: "not_read", CardsReason: "timeout"})
				d := Read(dir, "", at)
				if got := d.Refusal(c.model, c.model); got != "" {
					t.Fatalf("a failed read after %v refuses the installed model: %q", age, got)
				}
				if d.Refusal(c.more, c.more) == "" {
					t.Fatalf("a failed read after %v allows the larger %s", age, c.more)
				}
			})
		}
	}
}

func TestBusyCardRetryToday(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(86400*20000, 0)
	const row = "GPU-11111111-2222-3333-4444-555555555555 8151 "
	for i, free := range []string{"6151", "?", "6976", "6977", "6000"} {
		at := now.Add(time.Duration(i) * time.Hour)
		d, err := UpdateBudget(dir, strings.NewReader(row+free), i == 0, at, "")
		if err != nil {
			t.Fatal(err)
		}
		if i < 3 {
			if d.State != "too small" {
				t.Fatalf("refusal lost at %s: %+v", free, d)
			}
			if i == 0 {
				for _, message := range []string{d.Notice(), d.Refusal("text-8gb", "text-8gb")} {
					for _, part := range []string{"6151", "6977", "2000", "browser", "kit_update.sh", "again", "text-8gb"} {
						if !strings.Contains(message, part) {
							t.Errorf("missing %q in %q", part, message)
						}
					}
				}
			}
			if i == 1 && (!strings.Contains(d.Notice(), "could not read") || strings.Contains(d.Notice(), "0 MiB")) {
				t.Errorf("unknown reading: %q", d.Notice())
			}
			if i == 2 && !strings.Contains(d.Notice(), "6976") {
				t.Errorf("stale reading: %q", d.Notice())
			}
		} else if d.Model != "text-8gb" || Read(dir, "", at).Model != d.Model {
			t.Fatalf("retry at %s: %+v, daemon %+v", free, d, Read(dir, "", at))
		}
	}
}

// A large card that was refused and then has memory again must find its own class, not only the smallest.
func TestRefusedLargeCardRecoversItsClass(t *testing.T) {
	const row = "GPU-11111111-2222-3333-4444-555555555555 24576 "
	start := time.Unix(86400*20000+43200, 0)
	run := func(t *testing.T, steps []struct {
		hour int
		free string
		want string
	}) {
		t.Helper()
		dir := t.TempDir()
		for i, s := range steps {
			at := start.Add(time.Duration(s.hour) * time.Hour)
			d, err := UpdateBudget(dir, strings.NewReader(row+s.free), i == 0, at, "")
			if err != nil || d.pullName() != s.want || Read(dir, "", at).Model != d.Model {
				t.Fatalf("hour %d at %s: %+v %v, want %q, daemon %+v", s.hour, s.free, d, err, s.want, Read(dir, "", at))
			}
			if s.hour == 48 {
				for _, part := range []string{"6000", "6977", "18172", "text-8gb", "text-24gb", "kit_update.sh"} {
					if !strings.Contains(d.Notice(), part) {
						t.Errorf("refusal notice lacks %q: %q", part, d.Notice())
					}
				}
			}
		}
	}
	type step = struct {
		hour int
		free string
		want string
	}
	t.Run("regains its class the same day", func(t *testing.T) {
		run(t, []step{{0, "24000", "text-24gb"}, {24, "6000", "text-24gb"}, {48, "6000", "insufficient"},
			{49, "7100", "text-8gb"}, {50, "23000", "text-24gb"}, {51, "5000", "text-24gb"}})
	})
	t.Run("an in-between reading waits for a higher one", func(t *testing.T) {
		run(t, []step{{0, "24000", "text-24gb"}, {24, "6000", "text-24gb"}, {48, "6000", "insufficient"},
			{49, "7100", "text-8gb"}, {50, "7200", "text-8gb"}, {51, "23000", "text-24gb"}, {52, "7100", "text-24gb"}})
	})
	t.Run("the raise is taken once", func(t *testing.T) {
		run(t, []step{{0, "24000", "text-24gb"}, {24, "6000", "text-24gb"}, {48, "6000", "insufficient"},
			{49, "7100", "text-8gb"}, {50, "9500", "text-12gb"}, {51, "23000", "text-12gb"}})
	})
	t.Run("a later reading never lowers it", func(t *testing.T) {
		run(t, []step{{0, "24000", "text-24gb"}, {24, "6000", "text-24gb"}, {48, "6000", "insufficient"},
			{49, "9500", "text-12gb"}, {50, "7100", "text-12gb"}})
	})
	t.Run("the raise does not outlive its day", func(t *testing.T) {
		run(t, []step{{0, "24000", "text-24gb"}, {24, "6000", "text-24gb"}, {48, "6000", "insufficient"},
			{49, "7100", "text-8gb"}, {72, "7100", "text-8gb"}, {73, "23000", "text-8gb"}})
	})
	t.Run("no raise without a refusal", func(t *testing.T) {
		run(t, []step{{0, "7100", "text-8gb"}, {1, "23000", "text-8gb"}})
	})
}

// The visit every day of the reviewer's 60 days must not change model more often than before the raise rule.
func TestRefusalRaiseAddsNoOscillation(t *testing.T) {
	const uuid = "GPU-11111111-2222-3333-4444-555555555555"
	for _, tc := range []struct {
		total, low, high, every, changes, perDay int
	}{
		{8151, 6000, 8000, 24, 29, 1}, {12288, 6000, 7500, 24, 29, 1}, {24576, 6000, 7500, 24, 29, 1}, {24576, 6000, 20000, 24, 29, 1},
		{8151, 6000, 8000, 1, 60, 2}, {24576, 6000, 7500, 1, 60, 2}, {24576, 6000, 20000, 1, 60, 2},
	} {
		dir := t.TempDir()
		start := time.Unix(86400*20000+5*3600, 0)
		prev, changes, perDay := "", 0, map[int64]int{}
		for h := 0; h < 60*24; h += tc.every {
			free := tc.high
			if (h/24)%4 >= 2 && h%24 < 20 {
				free = tc.low
			} else if h%2 == 1 {
				free = tc.low
			}
			at := start.Add(time.Duration(h) * time.Hour)
			d, err := UpdateBudget(dir, strings.NewReader(fmt.Sprintf("%s %d %d", uuid, tc.total, free)), h == 0, at, "")
			if err != nil {
				t.Fatal(err)
			}
			if cur := d.pullName(); prev != "" && cur != prev {
				changes++
				perDay[at.Unix()/86400]++
			}
			prev = d.pullName()
		}
		most := 0
		for _, n := range perDay {
			most = max(most, n)
		}
		if changes > tc.changes || most > tc.perDay {
			t.Errorf("%+v: %d changes, %d in one day", tc, changes, most)
		}
	}
}

func TestInstalledCardPressure(t *testing.T) {
	const uuid = "GPU-11111111-2222-3333-4444-555555555555"
	for _, tc := range []struct {
		total, low      int
		installed, want string
	}{
		{8151, 6976, "text-8gb", ""}, {12288, 8999, "text-12gb", "text-8gb"}, {24576, 18171, "text-24gb", "text-12gb"},
	} {
		dir := t.TempDir()
		now := time.Unix(86400*20000, 0)
		for _, step := range []struct {
			hour, free int
			want       string
		}{
			{0, tc.total, tc.installed}, {24, tc.low, tc.installed}, {25, tc.total, tc.installed},
			{48, tc.low, tc.want}, {49, tc.total, tc.want},
		} {
			want := step.want
			if step.hour == 49 && want == "" {
				want = tc.installed
			}
			at := now.Add(time.Duration(step.hour) * time.Hour)
			row := fmt.Sprintf("%s %d %d", uuid, tc.total, step.free)
			d, err := UpdateBudget(dir, strings.NewReader(row), step.hour == 0, at, "")
			if err != nil || d.Model != want || (want == "" && d.State != "too small") {
				t.Errorf("%s hour %d: %+v %v, want %q", tc.installed, step.hour, d, err, want)
			}
		}
	}
}
