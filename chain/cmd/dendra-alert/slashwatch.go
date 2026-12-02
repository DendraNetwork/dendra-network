package main

import "fmt"

// The slash-burst alert reads the slash counters of the proof feed (slashes.events and slashes.total_udndr) at
// every pass and fires when the count rose by DENDRA_ALERT_SLASH_BURST_EVENTS or more within a window of
// DENDRA_ALERT_SLASH_WINDOW_H hours. The feed gives running totals, so the window is made of the readings kept in
// state.json, each dated by the time the feed built the snapshot it was read from.
//
// What the message says: how many events, over what time, how much was slashed in that time, and the threshold.
// It says nothing of who was slashed: the feed carries no stake and no list of the miners hit within the window
// (its "recent" list is the last events of the job listing, not of the window), so the alert does not claim a
// share of stake or a count of miners.

// maxSlashSamples caps what state.json keeps. At one pass every five minutes a window of 48 hours is 576 readings.
// A shorter pass interval fills the cap first, and the window then reaches back less far: the alert is less
// sensitive, never wrong.
const maxSlashSamples = 700

// recordSlashes adds a reading to the ones kept and returns what stays: the readings of the window ending at
// the new one. A reading with the time of the last one is the same snapshot and adds nothing. Two events make a
// new series, with nothing from before it: the feed's snapshot time went back, or a counter went down (jobs
// pruned, feed rebuilt), where a difference with the earlier readings would be a made-up number.
func recordSlashes(old []slashSample, s slashSample, windowS int64) []slashSample {
	if n := len(old); n > 0 {
		switch last := old[n-1]; {
		case s.At == last.At:
			return old
		case s.At < last.At:
			old = nil
		}
	}
	cut := 0
	for i, o := range old {
		if o.Events > s.Events || o.Total > s.Total {
			cut = i + 1
		}
	}
	kept := append(append([]slashSample(nil), old[cut:]...), s)
	start := 0
	for start < len(kept)-1 && kept[start].At < s.At-windowS {
		start++
	}
	kept = kept[start:]
	if len(kept) > maxSlashSamples {
		kept = kept[len(kept)-maxSlashSamples:]
	}
	return kept
}

// spanText writes a duration of seconds the way the messages do: seconds under two minutes, minutes after.
func spanText(s int64) string {
	if s < 120 {
		return fmt.Sprintf("%d s", s)
	}
	return fmt.Sprintf("%d min", s/60)
}

// slashBurst judges the readings kept: the rise of the counters from the oldest reading of the window to the
// newest. With one reading there is nothing to compare, which the note says, and nothing fires.
func (a *app) slashBurst(samples []slashSample) (string, []finding) {
	if len(samples) < 2 {
		return "slashes: no earlier reading in the window to compare with", nil
	}
	first, last := samples[0], samples[len(samples)-1]
	events, total, span := last.Events-first.Events, last.Total-first.Total, last.At-first.At
	note := fmt.Sprintf("slashes: %d in the last %s (alert from %d within %d h)", events, spanText(span), a.cfg.slashN, a.cfg.slashWinH)
	if events < int64(a.cfg.slashN) {
		return note, nil
	}
	return note, []finding{{
		Key:         "slash-burst",
		Fingerprint: fmt.Sprintf("x%d", events/int64(a.cfg.slashN)),
		Text: fmt.Sprintf("The proof feed counts %d new slash events in %s (%d to %d), %s DNDR slashed in that time. The alert fires from %d events within %d h.",
			events, spanText(span), first.Events, last.Events, dndr(fig{n: total, ok: true}), a.cfg.slashN, a.cfg.slashWinH),
		Read: fmt.Sprintf("curl -s %s (slashes.events, slashes.total_udndr)", a.cfg.proof),
	}}
}
