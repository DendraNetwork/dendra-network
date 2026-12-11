package main

import (
	"maps"
	"slices"
	"testing"
	"time"
)

// answers plays questions sent together, every round, to a class of cards that each take perAnswer.
func answers(class string, start time.Time, rounds, questions, cards int, perAnswer time.Duration) []asked {
	var out []asked
	free := make([]time.Time, cards)
	for r := range rounds {
		for i := range questions {
			sent := start.Add(time.Duration(r)*30*time.Minute + time.Duration(i)*time.Second)
			card := i % cards
			if free[card].Before(sent) {
				free[card] = sent
			}
			free[card] = free[card].Add(perAnswer)
			out = append(out, asked{Class: class, Sent: sent, Answered: free[card]})
		}
	}
	return out
}

func TestMinersOnOneCardCountAsTheCardsThatAnswer(t *testing.T) {
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	now := start.Add(10 * time.Hour) // 11:00, outside a trial
	for _, c := range []struct {
		name            string
		miners, cards   int
		perAnswer       time.Duration
		questions, want int
	}{
		{"eighteen miners on one card", 18, 1, 80 * time.Second, 18, 1},
		{"eighteen miners on four cards", 18, 4, 80 * time.Second, 18, 1},
		{"eighteen miners on eighteen cards", 18, 18, 80 * time.Second, 18, 18},
		{"eighteen cards asked twice each", 18, 18, 80 * time.Second, 36, 18},
		{"ten fast cards", 10, 10, 27 * time.Second, 20, 10},
		{"questions sent a few at a time say nothing", 18, 1, 80 * time.Second, 3, 18},
		{"three miners are too few to judge", 3, 1, 10 * time.Minute, 6, 3},
	} {
		speed := measureSpeed(answers("c", start, 8, c.questions, c.cards, c.perAnswer), now)
		got := countBySpeed(map[string]int{"c": c.miners}, speed, now)["c"]
		if c.name == "eighteen miners on four cards" {
			if got < 1 || got > 6 {
				t.Errorf("%s: counted %d", c.name, got)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s: counted %d, want %d", c.name, got, c.want)
		}
	}
}

func TestASlowClassChangesNoOther(t *testing.T) {
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	now := start.Add(10 * time.Hour)
	questions := append(answers("slow", start, 8, 18, 1, 80*time.Second), answers("fast", start, 8, 10, 10, 27*time.Second)...)
	slices.SortFunc(questions, func(a, b asked) int { return a.Sent.Compare(b.Sent) })
	online := map[string]int{"slow": 18, "fast": 10, "new": 6}
	kept := maps.Clone(online)
	got := countBySpeed(online, measureSpeed(questions, now), now)
	if !maps.Equal(got, map[string]int{"slow": 1, "fast": 10, "new": 6}) || !maps.Equal(online, kept) {
		t.Fatalf("counts %v, online %v", got, online)
	}
}

func TestASlowClassIsTriedAgain(t *testing.T) {
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	speed := measureSpeed(answers("c", start, 8, 18, 1, 80*time.Second), start.Add(10*time.Hour))
	online := map[string]int{"c": 18}
	for at, want := range map[string]int{"07:59": 1, "08:00": 9, "08:09": 9, "08:10": 1, "16:05": 9, "00:01": 9} {
		clock, _ := time.Parse("2006-01-02 15:04", "2026-12-09 "+at)
		if got := countBySpeed(online, speed, clock)["c"]; got != want {
			t.Errorf("%s: counted %d, want %d", at, got, want)
		}
	}
}

// A miner that is off must not make the questions of the others look as if they waited together.
func TestAMinerThatIsOffHoldsNoCardBusy(t *testing.T) {
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	var questions []asked
	for i := range 40 {
		questions = append(questions, asked{Class: "c", Sent: start.Add(time.Duration(i) * 11 * time.Minute)})
	}
	now := start.Add(10 * time.Hour)
	if got := countBySpeed(map[string]int{"c": 4}, measureSpeed(questions, now), now)["c"]; got != 4 {
		t.Fatalf("counted %d, want 4", got)
	}
}

// A few miners that are slow or off do not lower the count of the others of their class.
func TestAClassMostlyInTimeKeepsItsCount(t *testing.T) {
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	now := start.Add(10 * time.Hour)
	for late, want := range map[int]int{1: 10, 5: 10, 6: 4} {
		questions := answers("c", start, 8, 10, 10, 27*time.Second)
		for i := range questions {
			questions[i].Sent = questions[i].Sent.Truncate(30 * time.Minute)
			questions[i].Answered = questions[i].Sent.Add(27 * time.Second)
			if i%10 >= 10-late {
				questions[i].Answered = questions[i].Sent.Add(5 * time.Minute)
			}
		}
		speed := measureSpeed(questions, now)
		for i := range speed["c"] {
			speed["c"][i].Waiting = 9
		}
		if got := countBySpeed(map[string]int{"c": 10}, speed, now)["c"]; got != want {
			t.Errorf("%d of 10 late: counted %d, want %d", late, got, want)
		}
	}
}

func TestAnAnswerStillOnItsWayIsNotLate(t *testing.T) {
	now := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	var questions []asked
	for i := range 30 {
		questions = append(questions, asked{Class: "c", Sent: now.Add(-time.Minute + time.Duration(i)*time.Second)})
	}
	if speed := measureSpeed(questions, now); len(speed) != 0 {
		t.Fatalf("measured %v", speed)
	}
}

func TestRealCountsWithoutAMeasureKeepEveryMiner(t *testing.T) {
	w := &workload{now: time.Now, logf: t.Logf}
	if got := w.realCounts(map[string]int{"c": 18}); got["c"] != 18 {
		t.Fatalf("counted %v", got)
	}
	start := time.Date(2026, 12, 8, 1, 0, 0, 0, time.UTC)
	w.now = func() time.Time { return start.Add(10 * time.Hour) }
	speed := measureSpeed(answers("c", start, 8, 18, 1, 80*time.Second), w.now())
	w.speed.Store(&speed)
	if got := w.realCounts(map[string]int{"c": 18}); got["c"] != 1 {
		t.Fatalf("counted %v", got)
	}
}
