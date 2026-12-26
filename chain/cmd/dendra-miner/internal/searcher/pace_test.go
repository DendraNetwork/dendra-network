package searcher

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/cmd/internal/websearch"
)

// bench is a machine with a clock and dice of its own.
type bench struct {
	*testing.T
	dir   string
	o     Options
	clock time.Time
	dice  func() float64
	p     *pace
	every time.Duration // between two questions of inDays
}

func newBench(t *testing.T, o Options) *bench {
	if o.Cards == 0 {
		o.Cards = 1
	}
	b := &bench{T: t, dir: t.TempDir(), o: o, clock: time.Date(2026, 12, 22, 18, 30, 0, 0, time.UTC), dice: func() float64 { return 0.5 }, every: 20 * time.Minute}
	b.start()
	return b
}

func (b *bench) file() string { return filepath.Join(b.dir, paceFile) }

// start reads the record as a new process does. Nothing is closed before: a stop comes without warning.
func (b *bench) start() {
	b.Helper()
	folder := filepath.Join(b.dir, receiptsFolder)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		b.Fatal(err)
	}
	p, err := openPace(b.file(), receipts{folder}, b.o, func() time.Time { return b.clock }, func() float64 { return b.dice() })
	if err != nil {
		b.Fatal(err)
	}
	b.p = p
}

func (b *bench) after(d time.Duration) { b.clock = b.clock.Add(d) }

func three(figure int) []Engine {
	return []Engine{{"brave", figure}, {"bing", figure}, {"duckduckgo", figure}}
}

// once asks one engine for one search, and says what became of it.
func (b *bench) once(a webAsk, name string, said answer) (websearch.Reason, bool) {
	b.Helper()
	turn, why := b.p.web(a)
	if why != "" {
		return why, false
	}
	defer turn.done()
	test, ok := turn.take(name)
	if !ok {
		return websearch.ReasonPace, false
	}
	turn.heard(name, said)
	return "", test
}

func site(engines []Engine) webAsk { return webAsk{engines: engines, payeeMiners: 1, site: true} }

// inDays counts the requests that a machine that always has a question sends.
func (b *bench) inDays(days int, a webAsk) (n int) {
	b.Helper()
	for end := b.clock.AddDate(0, 0, days); b.clock.Before(end); b.after(b.every) {
		if turn, why := b.p.web(a); why == "" {
			for _, name := range turn.choices() {
				if _, ok := turn.take(name); ok {
					turn.heard(name, answered)
					n++
				}
			}
			turn.done()
		}
	}
	return n
}

func TestFigure(t *testing.T) {
	for _, c := range []struct {
		figure, machines int
		pod              bool
		want             float64
	}{
		{20, 1, false, 20}, {20, 3, false, 20}, {20, 10, false, 6}, {20, 50, false, 1.2}, {20, 200, false, 0.3},
		{2, 1, false, 2}, {2, 10, false, 0.6}, {2, 60, false, 0.1},
		{20, 1, true, 10}, {20, 10, true, 3}, {41, 1, false, 40}, {1000, 1, false, 40}, {1000, 30, false, 4},
		{20, 0, false, 0}, {0, 1, false, 0}, {-5, 1, false, 0},
	} {
		b := newBench(t, Options{Pod: c.pod})
		if got := b.p.figure(c.figure, c.machines); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("F=%d, %d machines, pod %v: %v a day, want %v", c.figure, c.machines, c.pod, got, c.want)
		}
	}
}

func TestMachinesBehindTheAddress(t *testing.T) {
	for _, c := range []struct{ cards, machines, payee, want int }{{1, 0, 0, 0}, {1, 0, 1, 1}, {2, 0, 5, 3}, {8, 0, 8, 1}, {8, 50, 8, 50}, {1, 1, 300, 1}} {
		b := newBench(t, Options{Cards: c.cards, Machines: c.machines})
		if got := b.p.behind(c.payee); got != c.want {
			t.Errorf("%d cards, %d said, %d miners paid to one account: %d machines, want %d", c.cards, c.machines, c.payee, got, c.want)
		}
	}
	b := newBench(t, Options{})
	if why, _ := b.once(webAsk{engines: three(20), site: true}, "bing", answered); why != websearch.ReasonUnavailable {
		t.Error("an engine is asked while nobody knows how many machines share the address:", why)
	}
}

func TestASlowMeter(t *testing.T) {
	one := []Engine{{"bing", 20}}
	b := newBench(t, Options{Machines: 200})
	if n := b.inDays(10, site(one)); n != 3 {
		t.Errorf("0.3 a day over ten days: %d requests, want 3", n)
	}
	// Filled to one at most: a machine that was off for a month has one request, not nine.
	b.after(30 * 24 * time.Hour)
	if n := b.inDays(1, site(one)); n != 1 {
		t.Errorf("after a month without a question: %d requests in a day, want 1", n)
	}
	// Started full, 200 machines would all search in the first hour.
	dice, first := rand.New(rand.NewPCG(1, 2)), 0
	for range 200 {
		b := newBench(t, Options{Machines: 200})
		b.dice = dice.Float64
		if why, _ := b.once(site(one), "bing", answered); why == "" {
			first++
		}
	}
	if first > 0 {
		t.Errorf("%d machines of 200 searched when they started", first)
	}
}

func TestAHallOfSixtyMachines(t *testing.T) {
	dice, total := rand.New(rand.NewPCG(3, 4)), 0
	for range 60 {
		b := newBench(t, Options{Machines: 60})
		b.dice, b.every = dice.Float64, 6*time.Hour // each question is flushed to the disk, which can be slow
		total += b.inDays(10, site([]Engine{{"bing", 2}}))
	}
	if total < 54 || total > 66 {
		t.Errorf("F=2 and 60 machines: %d requests in ten days from the address, want about 60", total)
	}
}

func TestOnlyTheEnginesOfThisKit(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	before, _ := os.Stat(b.file())
	for i := range 40 {
		a := site([]Engine{{fmt.Sprint("engine", i), 20}, {"bing", 20}, {fmt.Sprint("other", i), 20}})
		if turn, why := b.p.web(a); why != "" || strings.Join(turn.choices(), " ") != "bing" {
			t.Fatal("an engine of a later kit closes the others:", why)
		} else {
			turn.done()
		}
	}
	if len(b.p.r.Engines) != 1 {
		t.Errorf("%d engines are kept of a record of %d bytes", len(b.p.r.Engines), before.Size())
	}
	if why, _ := b.once(site([]Engine{{"yahoo", 20}}), "yahoo", answered); why != websearch.ReasonUnavailable {
		t.Error("an engine that this kit does not know:", why)
	}
}

func TestARestartNeitherResetsNorFills(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	a := site([]Engine{{"bing", 3}})
	for i := range 3 {
		if why, _ := b.once(a, "bing", answered); why != "" {
			t.Fatal("request", i+1, why)
		}
		b.after(time.Minute)
		b.start()
	}
	if why, _ := b.once(a, "bing", answered); why != websearch.ReasonPace {
		t.Error("a fourth request of the day after a restart:", why)
	}
	b.after(6 * time.Hour) // the next day
	if why, _ := b.once(a, "bing", answered); why != "" {
		t.Error("the next day:", why)
	}

	slow := newBench(t, Options{Machines: 200})
	n := 0
	for range 10 * 72 {
		slow.start()
		if why, _ := slow.once(site([]Engine{{"bing", 20}}), "bing", answered); why == "" {
			n++
		}
		slow.after(20 * time.Minute)
	}
	if n != 3 {
		t.Errorf("0.3 a day over ten days with a restart before each question: %d requests, want 3", n)
	}
	if why := b.p.search(); why != "" {
		t.Fatal(why)
	}
	b.start()
	if n := len(b.p.r.Searches); n != 1 {
		t.Errorf("%d searches of the hour after a restart, want 1", n)
	}
}

func TestTheWholeMachine(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	for i := range searchesAnHour {
		if why := b.p.search(); why != "" {
			t.Fatal("search", i+1, why)
		}
	}
	if why := b.p.search(); why != websearch.ReasonPace {
		t.Error("a sixty-first search in the hour:", why)
	}
	if b.after(time.Hour); b.p.search() != "" {
		t.Error("an hour later the machine still waits")
	}

	b = newBench(t, Options{Machines: 1})
	b.clock = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	a := site(three(40))
	names := []string{"brave", "bing", "duckduckgo"}
	hour, today := 0, 0
	for i := 0; b.clock.Hour() < 12; i++ {
		if why, _ := b.once(a, names[i%3], answered); why == "" {
			today++
			if b.clock.Hour() == 0 {
				hour++
			}
		}
		b.after(15 * time.Second)
	}
	if hour != webAnHour || today != webADay {
		t.Errorf("%d web searches in the first hour and %d in the day, want %d and %d", hour, today, webAnHour, webADay)
	}
	if searchesAnHour != 60 || webAnHour != 10 || webADay != 40 {
		t.Error("the plan says 60 an hour, 10 an hour and 40 a day")
	}
}

func TestTenSecondsApart(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	a := site(three(20))
	a.job = "job1"
	if why, _ := b.once(a, "bing", answered); why != "" {
		t.Fatal(why)
	}
	// The second round of the same question does not wait. A third would.
	if why, _ := b.once(a, "brave", answered); why != "" {
		t.Error("the second round of a question waits:", why)
	}
	if why, _ := b.once(a, "duckduckgo", answered); why != websearch.ReasonPace {
		t.Error("a third search under the same job:", why)
	}
	b.after(9 * time.Second)
	a.job = "job2"
	if why, _ := b.once(a, "duckduckgo", answered); why != websearch.ReasonPace {
		t.Error("nine seconds after:", why)
	}
	b.after(time.Second)
	if why, _ := b.once(a, "duckduckgo", answered); why != "" {
		t.Error("ten seconds after:", why)
	}
	// One engine: 10 s for each machine behind the address, an hour at most.
	for n, want := range map[int]time.Duration{1: 10 * time.Second, 12: 2 * time.Minute, 360: time.Hour, 100000: time.Hour} {
		if got := gap(n); got != want {
			t.Errorf("%d machines: %v between two requests to an engine, want %v", n, got, want)
		}
	}
	hall := newBench(t, Options{Machines: 6})
	one := site([]Engine{{"bing", 20}})
	if why, _ := hall.once(one, "bing", answered); why != "" {
		t.Fatal(why)
	}
	if hall.after(59 * time.Second); hall.p.r.Web.Ended == 0 {
		t.Fatal("the end of a search is not kept")
	}
	if why, _ := hall.once(one, "bing", answered); why != websearch.ReasonPace {
		t.Error("59 seconds after, with six machines:", why)
	}
	if hall.after(time.Second); true {
		if why, _ := hall.once(one, "bing", answered); why != "" {
			t.Error("60 seconds after, with six machines:", why)
		}
	}
}

func TestTheSecondCardNeverWaits(t *testing.T) {
	b := newBench(t, Options{Cards: 2, Machines: 1})
	first, why := b.p.web(site(three(20)))
	if why != "" {
		t.Fatal(why)
	}
	if _, why := b.p.web(site(three(20))); why != websearch.ReasonPace {
		t.Error("a second card beside the first:", why)
	}
	first.done() // it asked no engine: nothing was spent
	second, why := b.p.web(site(three(20)))
	if why != "" {
		t.Fatal("after the first card is done:", why)
	}
	second.done()
	if b.p.r.Web.Today != 0 {
		t.Error("a search that asked no engine was counted")
	}
}

func TestTheSharesOfTheAccounts(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	ordinary := func(account string) webAsk {
		return webAsk{engines: three(40), payeeMiners: 1, account: account}
	}
	names := []string{"brave", "bing", "duckduckgo"}
	try := func(a webAsk) websearch.Reason {
		b.after(6 * time.Minute)
		choice := names[0]
		if turn, why := b.p.web(a); why == "" {
			choice = turn.choices()[0]
			turn.done()
		}
		why, _ := b.once(a, choice, answered)
		return why
	}
	b.clock = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	for i := range 10 {
		if why := try(ordinary("dendra1a")); why != "" {
			t.Fatal("search", i+1, "of one account:", why)
		}
	}
	if why := try(ordinary("dendra1a")); why != websearch.ReasonPace {
		t.Error("an eleventh search of one account:", why)
	}
	b.start()
	if why := try(ordinary("dendra1a")); why != websearch.ReasonPace {
		t.Error("the same after a restart:", why)
	}
	for i := range 10 {
		if why := try(ordinary("dendra1b")); why != "" {
			t.Fatal("search", i+1, "of a second account:", why)
		}
	}
	if why := try(ordinary("dendra1c")); why != websearch.ReasonPace {
		t.Error("the others took more than their half before 18:00:", why)
	}
	b.clock = time.Date(2026, 12, 23, 17, 0, 0, 0, time.UTC)
	for i := range 8 {
		if why := try(site(three(40))); why != "" {
			t.Error("the site at 17:00, search", i+1, why)
		}
	}
	own := site(three(40))
	own.account = "dendra1a"
	if why := try(own); why != "" {
		t.Error("the site is limited like an account:", why)
	}
	if b.clock = time.Date(2026, 12, 23, 17, 59, 0, 0, time.UTC); true {
		if why, _ := b.once(ordinary("dendra1c"), "bing", answered); why != websearch.ReasonPace {
			t.Error("at 17:59:", why)
		}
	}
	b.clock = time.Date(2026, 12, 23, 18, 10, 0, 0, time.UTC)
	if why := try(ordinary("dendra1c")); why != "" {
		t.Error("after 18:00 the rest is for all:", why)
	}
	b.clock = time.Date(2026, 12, 24, 0, 10, 0, 0, time.UTC)
	if why := try(ordinary("dendra1a")); why != "" {
		t.Error("the next day:", why)
	}
	file, err := os.ReadFile(b.file())
	if err != nil || bytes.Contains(file, []byte("dendra1")) {
		t.Error("the record holds an account:", err)
	}
}

// With few requests a day, second tries must not eat what is kept for the site.
func TestTheSiteKeepsHalfOfTheRequestsToo(t *testing.T) {
	b := newBench(t, Options{Machines: 30}) // 2 a day for each of three engines
	b.clock = time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		account, first, second string
		both                   bool
	}{{"a", "brave", "bing", true}, {"b", "duckduckgo", "brave", false}} { // the half is reached in the middle of the second search
		turn, why := b.p.web(webAsk{engines: three(20), account: c.account})
		if why != "" {
			t.Fatal(c.account, why)
		}
		_, one := turn.take(c.first)
		_, two := turn.take(c.second)
		if !one || two != c.both {
			t.Error("the two requests of", c.account, "leave:", one, two)
		}
		turn.done()
		b.after(time.Hour)
	}
	if _, why := b.p.web(webAsk{engines: three(20), account: "c"}); why != websearch.ReasonPace {
		t.Error("more than half of six requests went to others:", why)
	}
	if n := b.inDays(0, site(nil)); n != 0 {
		t.Fatal(n)
	}
	for _, name := range []string{"brave", "bing", "duckduckgo"} {
		if why, _ := b.once(site(three(20)), name, answered); why != "" {
			t.Error("the site asks", name, why)
		}
		b.after(10 * time.Minute)
	}
}

// A network file that names no account as the site's keeps nothing for it: the accounts share the whole day.
func TestNothingIsKeptForASiteThatIsNotKnown(t *testing.T) {
	for _, noSite := range []bool{false, true} {
		b := newBench(t, Options{Machines: 30}) // 2 a day for each of three engines
		b.clock = time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
		for i, name := range []string{"brave", "bing", "duckduckgo", "brave", "bing", "duckduckgo"} {
			a := webAsk{engines: three(20), account: string(rune('a' + i)), noSite: noSite}
			want := websearch.Reason("")
			if !noSite && i >= 3 {
				want = websearch.ReasonPace
			}
			if why, _ := b.once(a, name, answered); why != want {
				t.Errorf("no site %v, request %d of 6 in the morning: %q, not %q", noSite, i+1, why, want)
			}
			b.after(20 * time.Minute)
		}
	}
}

func TestTheEngineLeastAskedComesFirst(t *testing.T) {
	dice, first := rand.New(rand.NewPCG(5, 6)), map[string]int{}
	for range 300 {
		b := newBench(t, Options{Machines: 1})
		b.dice = dice.Float64
		turn, why := b.p.web(site(three(20)))
		if why != "" {
			t.Fatal(why)
		}
		first[turn.choices()[0]]++
		turn.done()
	}
	for _, name := range []string{"brave", "bing", "duckduckgo"} {
		if first[name] < 70 {
			t.Errorf("ties: %v, want about 100 each", first)
		}
	}
	b := newBench(t, Options{Machines: 1})
	b.dice = dice.Float64
	for _, name := range []string{"brave", "duckduckgo"} {
		if why, _ := b.once(site(three(20)), name, answered); why != "" {
			t.Fatal(why)
		}
		b.after(time.Minute)
	}
	turn, _ := b.p.web(site(three(20)))
	if got := turn.choices(); len(got) != 3 || got[0] != "bing" {
		t.Error("brave and duckduckgo were asked once:", got)
	}
}

// resting is how long an engine still rests.
func (b *bench) resting(name string) time.Duration {
	if e := b.p.r.Engines[name]; e != nil {
		return max(0, time.Unix(e.Rest, 0).Sub(b.clock))
	}
	return 0
}

func TestTheRestsAtHome(t *testing.T) {
	a := webAsk{engines: []Engine{{"bing", 40}}, account: "a"}
	next := func(b *bench) {
		b.after(b.resting("bing") + time.Second)
		b.start()
	}
	t.Run("a refusal, a good harmless query, a refusal again", func(t *testing.T) {
		b := newBench(t, Options{Machines: 3})
		b.clock = time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
		if why, _ := b.once(a, "bing", refused); why != "" || b.resting("bing") != time.Hour {
			t.Fatal("the first refusal:", why, b.resting("bing"))
		}
		b.start()
		b.after(59 * time.Minute)
		if why, _ := b.once(site(a.engines), "bing", answered); why != websearch.ReasonResting {
			t.Error("asked again during its rest, after a restart:", why)
		}
		next(b)
		if why, _ := b.once(a, "bing", answered); why != websearch.ReasonPace {
			t.Error("the account whose query was refused asks again the same day:", why)
		}
		if why, test := b.once(site(a.engines), "bing", answered); why != "" || !test {
			t.Fatal("the first request after the rest is not the harmless one:", why, test)
		}
		b.after(time.Minute)
		if why, test := b.once(site(a.engines), "bing", refused); why != "" || test || b.resting("bing") != 24*time.Hour {
			t.Error("a second refusal of the same day:", why, test, b.resting("bing"))
		}
		for _, want := range []time.Duration{48 * time.Hour, 72 * time.Hour, 72 * time.Hour} {
			next(b)
			if why, _ := b.once(site(a.engines), "bing", refused); why != "" || b.resting("bing") != want {
				t.Errorf("%s: rests %v, want %v", why, b.resting("bing"), want)
			}
		}
		next(b)
		if why, _ := b.once(a, "bing", answered); why != "" {
			t.Error("the account asks again days later:", why)
		}
		b.after(25 * time.Hour)
		_, _ = b.once(site(a.engines), "bing", answered)
		b.after(time.Hour)
		if _, _ = b.once(site(a.engines), "bing", refused); b.resting("bing") != time.Hour {
			t.Error("a refusal after a good day is a first one: rests", b.resting("bing"))
		}
	})
	t.Run("the harmless query is refused", func(t *testing.T) {
		b := newBench(t, Options{Machines: 1})
		_, _ = b.once(a, "bing", refused)
		next(b)
		if _, test := b.once(site(a.engines), "bing", refused); !test || b.resting("bing") != 24*time.Hour {
			t.Error(test, b.resting("bing"))
		}
	})
	t.Run("too many requests", func(t *testing.T) {
		b := newBench(t, Options{Machines: 1})
		if _, _ = b.once(a, "bing", tooMany); b.resting("bing") != 24*time.Hour {
			t.Error(b.resting("bing"))
		}
		next(b)
		if _, _ = b.once(site(a.engines), "bing", tooMany); b.resting("bing") != 48*time.Hour {
			t.Error(b.resting("bing"))
		}
	})
}

func TestTheRestsInAHall(t *testing.T) {
	b := newBench(t, Options{Machines: 4})
	b.dice = func() float64 { return 0.25 }
	one := []Engine{{"bing", 40}}
	for i, want := range []time.Duration{30 * time.Hour, 54 * time.Hour, 78 * time.Hour, 78 * time.Hour} {
		why, test := b.once(site(one), "bing", refused)
		if why != "" || test || b.resting("bing") != want {
			t.Errorf("refusal %d: %s, harmless %v, rests %v, want %v", i+1, why, test, b.resting("bing"), want)
		}
		b.after(b.resting("bing") + time.Second)
	}
}

// Three answers in a row that this kit cannot read make the engine rest. A good page starts the count again, a fault of our own line
// does not.
func TestAnswersThatCannotBeReadInARow(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	words := []string{"bridge", "river", "castle", "market", "garden", "harbour", "forest"}
	for i, said := range []answer{unread, unread, answered, unread, ourFault, unread, unread} {
		b.after(10 * time.Minute)
		a := site([]Engine{{"bing", 40}})
		a.query, a.job = words[i], words[i]
		if why, _ := b.once(a, "bing", said); why != "" {
			t.Fatal(words[i], why)
		}
		want := time.Duration(0)
		if i == len(words)-1 {
			want = 6 * time.Hour
		}
		if rest := b.resting("bing"); rest != want {
			t.Errorf("answer %d: it rests %v, want %v", i+1, rest, want)
		}
	}
}

func TestFailuresAndEmptyAnswers(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	b.clock = time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	a := site([]Engine{{"bing", 40}})
	ask := func(said answer) (test bool) {
		b.Helper()
		b.after(b.resting("bing") + 10*time.Minute)
		why, test := b.once(a, "bing", said)
		if why != "" {
			b.Fatal(why)
		}
		return test
	}
	for i, want := range []time.Duration{10 * time.Minute, 10 * time.Minute, 6 * time.Hour} {
		if ask(silent); b.resting("bing") != want {
			t.Errorf("no answer, %d in a row: rests %v, want %v", i+1, b.resting("bing"), want)
		}
	}
	for range 5 {
		if ask(ourFault); b.resting("bing") != 0 {
			t.Error("our own line counted against the engine")
		}
	}
	if ask(nothing); ask(answered) || ask(nothing) || ask(nothing) {
		t.Error("a harmless query before two empty answers in a row")
	}
	if !ask(answered) || ask(answered) {
		t.Error("two empty answers in a row are followed by one harmless query")
	}
	for range 3 {
		if ask(odd) {
			t.Error("a harmless query before three odd pages")
		}
	}
	if !ask(nothing) {
		t.Error("three odd pages are followed by the harmless query")
	}
	if e := b.p.r.Engines["bing"]; e.Why != restBroken || time.Unix(e.Rest, 0).UTC() != time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC) {
		t.Errorf("the harmless query found nothing: %s until %v", e.Why, time.Unix(e.Rest, 0).UTC())
	}
	b.start()
	if !ask(answered) || ask(answered) {
		t.Error("the next day starts with the harmless query")
	}
}

// The search tool kept a request to itself: the slow meter, the whole part of the figure and the share of the accounts have it back.
func TestARequestThatWasNotSent(t *testing.T) {
	for _, c := range []struct {
		machines int
		account  string
	}{{1, ""}, {1, "a"}, {50, ""}, {50, "a"}, {200, ""}, {200, "a"}} { // 20 a day, 1.2 and 0.3
		b := newBench(t, Options{Machines: c.machines})
		b.dice = func() float64 { return 1 }
		ask := func(said answer) websearch.Reason {
			a := webAsk{engines: []Engine{{"bing", 20}}, account: c.account, site: c.account == ""}
			why, _ := b.once(a, "bing", said)
			b.after(time.Minute * 6)
			return why
		}
		left := func() (int, float64, int) {
			e := b.p.r.Engines["bing"]
			return e.Whole, math.Round(e.Level * 100), b.p.r.Web.Requests
		}
		if why := ask(unsent); why != "" {
			t.Fatal(c, why)
		}
		if whole, level, requests := left(); whole != 0 || level != 100 || requests != 0 {
			t.Errorf("%+v: of a request that was not sent stay %d whole, a meter at %v and %d of the accounts", c, whole, level, requests)
		}
	}
}

// What the search tool sent beyond the one request is counted, on the day or as a debt of the slow meter.
func TestRequestsBeyondTheFirst(t *testing.T) {
	for _, c := range []struct {
		machines, whole int
		level           float64
	}{{1, 2, 1}, {50, 1, 0}, {200, 0, -1}} { // 20 a day, 1.2 and 0.3
		b := newBench(t, Options{Machines: c.machines})
		b.dice = func() float64 { return 1 }
		a := webAsk{engines: []Engine{{"bing", 20}}, account: "a", job: "job"}
		turn, why := b.p.web(a)
		if why != "" {
			t.Fatal(why)
		}
		if _, ok := turn.take("bing"); !ok {
			t.Fatal("not taken")
		}
		turn.again("bing", 0)
		turn.again("bing", -1)
		turn.again("bing", 1)
		turn.done()
		b.start()
		if e := b.p.r.Engines["bing"]; e.Asked != 2 || e.Whole != c.whole || e.Level != c.level || b.p.r.Web.Requests != 2 || b.p.r.Web.Today != 1 {
			t.Errorf("%d machines: %+v, %+v", c.machines, *e, b.p.r.Web)
		}
	}
	// The process may stop before its search ends: what was sent is already on disk.
	stopped := newBench(t, Options{Machines: 1})
	turn, _ := stopped.p.web(site([]Engine{{"bing", 20}}))
	_, _ = turn.take("bing")
	turn.again("bing", 1)
	stopped.start()
	if e := stopped.p.r.Engines["bing"]; e == nil || e.Asked != 2 || e.Whole != 2 || stopped.p.r.Web.Rounds != 1 {
		t.Errorf("after a stop in the middle of a search: %+v, %+v", e, stopped.p.r.Web)
	}
	// A hall that has 0.3 a day pays the debt before it asks again: two requests, then none for a week.
	b := newBench(t, Options{Machines: 200})
	b.dice = func() float64 { return 1 }
	turn, _ = b.p.web(site(three(20)[:1]))
	_, _ = turn.take("brave")
	turn.again("brave", 1)
	turn.done()
	if n := b.inDays(6, site(three(20)[:1])); n != 0 {
		t.Error(n, "requests in the six days after")
	}
	if n := b.inDays(2, site(three(20)[:1])); n != 1 {
		t.Error(n, "requests in the two days after that")
	}
}

// The tag of an account must say nothing the next day, nor on another machine.
func TestATagLivesOneDay(t *testing.T) {
	b, other := newBench(t, Options{}), newBench(t, Options{})
	tag := func(b *bench) string { b.p.mu.Lock(); defer b.p.mu.Unlock(); return b.p.r.tag("dendra1a") }
	first := tag(b)
	if b.start(); tag(b) != first {
		t.Error("the tag changes with a restart: the count of the account is lost")
	}
	b.after(24 * time.Hour)
	if b.p.search(); tag(b) == first || tag(other) == first {
		t.Error("one account has the same tag on two days, or on two machines")
	}
}

// Counts are lost only with 24 hours of rest, however the program stops and whatever the clock does.
func TestALossIsNeverForgotten(t *testing.T) {
	used := func(t *testing.T) *bench {
		b := newBench(t, Options{Machines: 1})
		if why, _ := b.once(site(three(20)), "bing", tooMany); why != "" {
			t.Fatal(why)
		}
		b.after(time.Minute)
		return b
	}
	rests := func(b *bench, when string) {
		b.Helper()
		if why, _ := b.once(site(three(20)), "brave", answered); why != websearch.ReasonResting {
			b.Errorf("%s: an engine is asked: %q", when, why)
		}
		var st Status
		if err := b.p.status(&st); err != nil || st.RecordLost == nil {
			b.Errorf("%s: the status does not say so: %v", when, err)
		}
	}
	t.Run("the clock goes back, the status is read, the program stops", func(t *testing.T) {
		b := used(t)
		b.after(-2 * time.Hour)
		var st Status
		if err := b.p.status(&st); err != nil {
			t.Fatal(err)
		}
		b.start()
		rests(b, "after a restart")
	})
	t.Run("a record that cannot be read, on a full disk", func(t *testing.T) {
		b := used(t)
		_ = os.WriteFile(b.file(), []byte("cut"), 0o600)
		if err := os.Mkdir(b.file()+".new", 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := openPace(b.file(), b.p.receipts, b.o, func() time.Time { return b.clock }, b.dice); err == nil {
			t.Error("it starts without a record")
		}
		_ = os.Remove(b.file() + ".new")
		b.start()
		rests(b, "once there is space")
	})
	t.Run("a start on 1 January 2020", func(t *testing.T) {
		b := used(t)
		right := b.clock
		b.clock = time.Date(2020, 1, 1, 0, 0, 5, 0, time.UTC)
		b.start()
		if why, _ := b.once(site(three(20)), "brave", answered); why != websearch.ReasonUnavailable {
			t.Error("an engine is asked with a clock that cannot be right:", why)
		}
		if b.p.stopped("sha256:one") != true {
			t.Error("the search tool is used before the record was read")
		}
		if why := b.p.search(); why != websearch.ReasonUnavailable {
			t.Error("a search with a clock that cannot be right:", why)
		}
		b.clock = right.Add(time.Minute)
		if why, _ := b.once(site([]Engine{{"bing", 20}}), "bing", answered); why != websearch.ReasonResting {
			t.Error("the engine that refused is asked again:", why)
		}
		if e := b.p.r.Engines["bing"]; e == nil || e.Asked != 1 || b.p.r.Lost != nil {
			t.Error("the record was given up for a clock that was wrong for a minute")
		}
	})
	t.Run("a start with a clock some weeks late, twice", func(t *testing.T) {
		b := used(t)
		b.after(60 * 24 * time.Hour)
		if why, _ := b.once(site(three(20)), "bing", tooMany); why != "" {
			t.Fatal(why)
		}
		right := b.clock
		for range 2 {
			b.clock = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
			b.start()
			rests(b, "with the late clock")
			b.after(2 * time.Hour)
			b.p.search()
		}
		b.clock = right.Add(time.Minute)
		rests(b, "once the clock is right")
		b.clock = right.Add(23 * time.Hour)
		b.start()
		rests(b, "23 hours later")
		b.clock = right.Add(24*time.Hour + time.Second)
		if why, _ := b.once(site(three(20)), "brave", answered); why != "" {
			t.Error("the engines never come back:", why)
		}
	})
}

func TestTheLastLossesAreKept(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	r, err := setAside(filepath.Join(t.TempDir(), "pace"), now, make([]int64, 100))
	if err != nil || len(r.Lost) != lostMax || r.Lost[lostMax-1] != now.Unix() {
		t.Error(r, err)
	}
}

func TestARecordTooLongToBeReadIsNotWritten(t *testing.T) {
	b := newBench(t, Options{})
	before, _ := os.ReadFile(b.file())
	for i := range 40_000 {
		b.p.r.Sources[fmt.Sprintf("%030d", i)] = &sourceRecord{}
	}
	if why := b.p.search(); why != websearch.ReasonUnavailable {
		t.Error("a search is done, and its count will be lost:", why)
	}
	if after, _ := os.ReadFile(b.file()); !bytes.Equal(before, after) {
		t.Error("the record was replaced by one that cannot be read")
	}
}

func TestARecordThatCannotBeRead(t *testing.T) {
	used := func(t *testing.T) *bench {
		b := newBench(t, Options{Machines: 1})
		if why, _ := b.once(site(three(20)), "bing", answered); why != "" {
			t.Fatal(why)
		}
		return b
	}
	for name, damage := range map[string]func(b []byte) []byte{
		"cut in the middle":     func(b []byte) []byte { return b[:len(b)/2] },
		"cut after its sum":     func(b []byte) []byte { return b[:bytes.IndexByte(b, '\n')+1] },
		"empty":                 func([]byte) []byte { return nil },
		"of a later form":       func(b []byte) []byte { return bytes.Replace(b, []byte("pace/1 "), []byte("pace/2 "), 1) },
		"with a smaller count":  func(b []byte) []byte { return bytes.Replace(b, []byte(`"Asked":1`), []byte(`"Asked":0`), 1) },
		"something else":        func([]byte) []byte { return []byte("{}") },
		"of a clock in advance": nil,
	} {
		t.Run(name, func(t *testing.T) {
			b := used(t)
			if damage == nil {
				b.after(-2 * time.Hour)
			} else {
				old, _ := os.ReadFile(b.file())
				damaged := damage(bytes.Clone(old))
				if bytes.Equal(old, damaged) {
					t.Fatal("nothing was damaged")
				}
				if err := os.WriteFile(b.file(), damaged, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			b.start()
			if _, err := os.Stat(b.file() + ".unreadable"); err != nil {
				t.Error("the old record is not set aside:", err)
			}
			if why := b.p.search(); why != "" {
				t.Error("the open sources wait too:", why)
			}
			if why, _ := b.once(site(three(20)), "bing", answered); why != websearch.ReasonResting {
				t.Error("an engine is asked:", why)
			}
			b.after(23 * time.Hour)
			b.start()
			if why, _ := b.once(site(three(20)), "bing", answered); why != websearch.ReasonResting {
				t.Error("an engine is asked 23 hours later, after a restart:", why)
			}
			var st Status
			left := time.Hour
			if damage == nil { // the counts were those of a time two hours ahead, which has come meanwhile
				left += 2 * time.Hour
			}
			if err := b.p.status(&st); err != nil || st.RecordLost == nil || st.RecordLost.Sub(b.clock) != left {
				t.Error("the status does not say so:", st.RecordLost, err)
			}
			b.after(left)
			if why, _ := b.once(site(three(20)), "bing", answered); why != "" {
				t.Error("the engines never come back:", why)
			}
		})
	}
	t.Run("the clock goes back a few minutes", func(t *testing.T) {
		b := used(t)
		b.after(-10 * time.Minute)
		if b.start(); b.p.r.Lost != nil || b.p.r.Engines["bing"].Asked != 1 {
			t.Error("the counts of the day are lost")
		}
	})
	t.Run("the clock goes back two days while it runs", func(t *testing.T) {
		b := used(t)
		b.after(-48 * time.Hour)
		if why, _ := b.once(site(three(20)), "bing", answered); why != websearch.ReasonResting {
			t.Error(why)
		}
	})
	t.Run("a stop in the middle of a writing", func(t *testing.T) {
		b := used(t)
		before, _ := os.ReadFile(b.file())
		other := filepath.Join(t.TempDir(), "the same file")
		if err := os.Link(b.file(), other); err != nil {
			t.Fatal(err)
		}
		b.after(10 * time.Minute)
		if why, _ := b.once(site(three(20)), "brave", answered); why != "" {
			t.Fatal(why)
		}
		if after, err := os.ReadFile(other); err != nil || !bytes.Equal(before, after) {
			t.Error("the old record was written over, and not replaced:", err)
		}
	})
	t.Run("a slow meter then starts empty", func(t *testing.T) {
		b := newBench(t, Options{Machines: 200})
		b.dice = func() float64 { return 0.99 }
		_ = os.WriteFile(b.file(), []byte("x"), 0o600)
		b.start()
		b.after(25 * time.Hour)
		for range 2 {
			if why, _ := b.once(site([]Engine{{"bing", 20}}), "bing", answered); why != websearch.ReasonPace {
				t.Error("the meter did not start empty:", why)
			}
			b.after(2 * time.Hour) // 0.025 more: enough for a meter that began at 0.99
		}
	})
}

// Nothing leaves that was not written down first.
func TestADiskThatTakesNothing(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	turn, why := b.p.web(site(three(20)))
	if why != "" {
		t.Fatal(why)
	}
	b.p.path = filepath.Join(b.dir, "gone", "pace")
	if _, ok := turn.take("bing"); ok {
		t.Error("an engine is asked, and the count is not kept")
	}
	if why := b.p.search(); why != websearch.ReasonUnavailable {
		t.Error("a search:", why)
	}
	if _, why := b.p.ask(wikipedia, "job1"); why != websearch.ReasonUnavailable {
		t.Error("an open source:", why)
	}
	b.p.path = b.file()
	b.p.receipts.dir = filepath.Join(b.dir, "gone")
	if _, why := b.p.ask(github, "job1"); why != websearch.ReasonUnavailable {
		t.Error("a request without a receipt:", why)
	}
}

func TestAnOpenSourceWaits(t *testing.T) {
	b := newBench(t, Options{})
	sent := 0
	for range 300 { // 30 seconds
		if wait, why := b.p.ask(github, "job1"); wait == 0 && why == "" {
			sent++
		}
		b.after(100 * time.Millisecond)
	}
	if b.start(); sent != 10 {
		t.Errorf("%d searches on GitHub in 30 seconds, want 10, its limit for a minute", sent)
	}
	if _, why := b.p.ask(github, "job1"); why != websearch.ReasonPace {
		t.Error("a restart gives more:", why)
	}
	if b.after(31 * time.Second); true {
		if wait, why := b.p.ask(github, "job1"); wait != 0 || why != "" {
			t.Error("a minute after the first one:", wait, why)
		}
	}
	first, _ := b.p.ask(wikipedia, "job1")
	second, _ := b.p.ask(wikipedia, "job1")
	if first != 0 || second < 200*time.Millisecond {
		t.Error("Wikipedia is asked more than five times a second:", first, second)
	}
	b.p.rest(wikipedia, 2*time.Hour)
	b.start()
	b.after(119 * time.Minute)
	if _, why := b.p.ask(wikipedia, "job1"); why != websearch.ReasonResting {
		t.Error("asked during its rest, after a restart:", why)
	}
	b.after(time.Minute)
	if _, why := b.p.ask(wikipedia, "job1"); why != "" {
		t.Error("after its rest:", why)
	}
}

func TestAnOpenSourceIsAskedAfterASmallStepBack(t *testing.T) {
	for _, restart := range []bool{false, true} {
		b := newBench(t, Options{})
		if _, why := b.p.ask(wikipedia, "job1"); why != "" {
			t.Fatal(why)
		}
		if b.after(-50 * time.Minute); restart {
			b.start()
		}
		sent := 0
		for range 60 * 4 { // a minute
			if wait, why := b.p.ask(wikipedia, "job1"); wait == 0 && why == "" {
				sent++
			}
			b.after(250 * time.Millisecond)
		}
		if sent < 40 || sent > wikipedia.aMinute {
			t.Errorf("restart %v: %d requests to Wikipedia in the minute after a step back of 50, want about 100", restart, sent)
		}
		b.after(2 * time.Hour)
		if b.p.search(); b.p.r.At != b.clock.Unix() {
			t.Error("the time never comes back to the clock's")
		}
	}
}

func TestATwiceCutTool(t *testing.T) {
	b := newBench(t, Options{})
	for _, cut := range []bool{true, false, true} {
		b.p.passed("sha256:one", cut)
		if b.start(); b.p.stopped("sha256:one") {
			t.Fatal("stopped before two cuts in a row")
		}
	}
	b.p.passed("sha256:one", true)
	if b.start(); !b.p.stopped("sha256:one") || b.p.stopped("sha256:two") || b.p.stopped("") {
		t.Error("two cuts in a row stop this image and no other, restart included")
	}
	var st Status
	if err := b.p.status(&st); err != nil || st.ToolStopped != "sha256:one" {
		t.Error("the status does not say so:", st.ToolStopped, err)
	}
}

func TestReceipts(t *testing.T) {
	b := newBench(t, Options{Machines: 1})
	old := filepath.Join(b.p.receipts.dir, "2026-09-22")
	kept := filepath.Join(b.p.receipts.dir, "2026-09-23")
	other := filepath.Join(b.p.receipts.dir, "1999-notes.txt")
	files := []string{old, kept, other}
	for i := range receiptProof - 1 {
		files = append(files, filepath.Join(b.p.receipts.dir, fmt.Sprintf("2026-12-0%d", i+1)))
	}
	for _, p := range files {
		if err := os.WriteFile(p, []byte(filepath.Base(p)+" line\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b.clock = time.Date(2026, 12, 22, 9, 8, 7, 0, time.UTC)
	_ = os.Remove(b.file())
	b.start()
	if _, why := b.p.ask(wikipedia, "job1766394487000"); why != "" {
		t.Fatal(why)
	}
	b.after(time.Minute)
	a := site(three(20))
	a.job = "whatever words\na stranger writes"
	if why, _ := b.once(a, "bing", answered); why != "" {
		t.Fatal(why)
	}
	var out strings.Builder
	if err := Receipts(b.dir, &out); err != nil {
		t.Fatal(err)
	}
	want := "2026-09-23 line\n2026-12-01 line\n2026-12-02 line\n2026-12-03 line\n2026-12-04 line\n2026-12-05 line\n2026-12-06 line\n2026-12-22T09:08:07Z wikipedia job1766394487000\n2026-12-22T09:09:07Z bing sha256:"
	if got := out.String(); !strings.HasPrefix(got, want) || strings.Count(got, "\n") != 9 || strings.Contains(got, "stranger") {
		t.Errorf("the receipts are\n%s", got)
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("a receipt of 91 days is kept")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("a file that is not a receipt was removed")
	}
}

// Nothing but these lines shows what left the machine: a clock that is wrong for a day must not remove them.
func TestAClockAheadKeepsTheReceipts(t *testing.T) {
	b := newBench(t, Options{})
	if _, why := b.p.ask(wikipedia, "job1"); why != "" {
		t.Fatal(why)
	}
	right := b.clock
	b.after(365 * 24 * time.Hour)
	for range receiptProof - 1 {
		if _, why := b.p.ask(wikipedia, "job2"); why != "" {
			t.Fatal(why)
		}
		b.after(24 * time.Hour)
	}
	b.clock = right.Add(24 * time.Hour)
	if _, why := b.p.ask(wikipedia, "job3"); why != "" {
		t.Fatal(why)
	}
	var out strings.Builder
	if err := Receipts(b.dir, &out); err != nil || !strings.Contains(out.String(), "job1") || !strings.Contains(out.String(), "job3") {
		t.Errorf("the receipts of the right days are gone: %v\n%s", err, out.String())
	}
}
