package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/DendraNetwork/dendra-network/chain/internal/workloadobs"
)

// spreadDay pays every job the moment it is drawn, between two times of one UTC day, and counts the jobs of each hour.
// size gives the miners online at each time.
func spreadDay(from, to time.Duration, size func(time.Duration) int) (hours [24]int, paid int) {
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	s := state{Day: day.Format(time.DateOnly), Use: map[string]usage{}, Slots: map[int]jobSlot{}}
	for at := from; at < to; at += 10 * time.Second {
		n := size(at)
		models, online := fleet(map[string][2]int{"text-8gb": {n, n}})
		// A zone ahead of UTC reads the same day: the target follows the UTC day, not the machine's.
		now := day.Add(at).In(time.FixedZone("ahead", 9*3600))
		m, _ := choose(models, keepOnline(models, online), &s, 168, now)
		if m == nil {
			continue
		}
		s.Active = &workloadobs.Job{BudgetDay: s.Day, Model: m.ID, Class: m.Class, JobID: fmt.Sprint(at)}
		s.Pending, s.QuotaHeld, s.Reservation = s.Active.JobID, true, m.Fee
		s.countQuestion()
		s.finishSlot(m.Fee, false)
		s.creditPayment(s.Day, m.Class)
		hours[int(at/time.Hour)]++
		paid++
	}
	return hours, paid
}

func TestDailyTargetIsSpreadOverTheDay(t *testing.T) {
	hours, paid := spreadDay(0, 24*time.Hour, func(time.Duration) int { return 4 })
	if paid != 4*168 {
		t.Errorf("%d jobs paid, want the whole target", paid)
	}
	for h, n := range hours {
		// 168 jobs over 22 hours are 7.6 an hour for each of the four miners, with two more each at midnight.
		low, high := 30, 31
		switch {
		case h == 0:
			low, high = 38, 39
		case h == 21:
			low, high = 22, 31
		case h >= 22:
			low, high = 0, 0
		}
		if n < low || n > high {
			t.Errorf("hour %d: %d jobs, want %d to %d", h, n, low, high)
		}
	}
}

// An interruption, or miners that come late, take nothing from the day's target.
func TestSpreadDayCatchesUp(t *testing.T) {
	hours, paid := spreadDay(18*time.Hour, 24*time.Hour, func(time.Duration) int { return 4 })
	if paid != 4*168 || hours[18] < 360 {
		t.Errorf("started at 18:00: %d jobs paid, %d in the first hour", paid, hours[18])
	}
	hours, paid = spreadDay(0, 24*time.Hour, func(at time.Duration) int {
		if at < 23*time.Hour {
			return 2
		}
		return 3
	})
	if paid != 3*168 || hours[23] != 168 {
		t.Errorf("a miner online at 23:00: %d jobs paid, %d in that hour", paid, hours[23])
	}
}

func TestPacedTarget(t *testing.T) {
	day := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		jobs int64
		at   time.Duration
		want int64
	}{
		{168, 0, 8}, {168, 11 * time.Hour, 344}, {168, 22 * time.Hour, 672}, {168, 24*time.Hour - 1, 672},
		{1, 0, 4}, {2, time.Hour, 8}, {20000, 24*time.Hour - 1, 80000},
	} {
		if got := paced(c.jobs, 4, day.Add(c.at)); got != c.want {
			t.Errorf("%d jobs at %s: %d, want %d", c.jobs, c.at, got, c.want)
		}
	}
	if got := paced(168, 0, day); got != 0 {
		t.Errorf("no miner: %d", got)
	}
}
