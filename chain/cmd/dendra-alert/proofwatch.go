package main

import (
	"context"
	"errors"
	"fmt"
)

// The proof feed (jobs, audits, held funds, slashes) is what the board and the public explorer show. When its
// builds fail it keeps serving the last snapshot it built, with its figures real but old. The proof check reads
// the feed once per pass and answers in three ways about it:
//
//   - fresh: the snapshot is at most DENDRA_ALERT_PROOF_MAX_AGE_S seconds old. Nothing fires.
//   - old: the snapshot is older than that. proof-stale fires.
//   - unreadable: the feed did not answer, answered with no built snapshot, or sent a time that cannot be an
//     age (zero, or ahead of this host's clock). The check returns an error, which after
//     DENDRA_ALERT_UNKNOWN_PASSES passes raises proof-unreadable. An unreadable feed is never read as fresh.
//
// A stop planned by the upgrade plan (plan.go) leaves the feed old and then silent, and says so in the note
// instead of firing. No message of this check quotes the feed's own reason text or any log.

// proofAge reads the age of the snapshot against the clock of the pass, in seconds. It refuses what cannot be
// an age: the feed without a refresh section or without a built snapshot, a time of 0 or below, and a time
// ahead of the clock, which would read as the freshest snapshot possible.
func (a *app) proofAge(p proofFeed) (int64, error) {
	if err := p.check(); err != nil {
		return 0, err
	}
	gen := *p.Refresh.Generated
	if gen <= 0 {
		return 0, fmt.Errorf("the proof feed's snapshot time is %d, which is not a time", gen)
	}
	age := a.now().Unix() - gen
	if age < 0 {
		return 0, fmt.Errorf("the proof feed's snapshot time is %d s ahead of this host's clock", -age)
	}
	return age, nil
}

// slashReading takes the slash counters of the snapshot. A counter the feed sent as null could not be measured:
// it is not read as 0, which would be a quiet network nobody measured. An omitted counter is a measured 0, as in
// the board.
func slashReading(p proofFeed) (slashSample, error) {
	s := p.Slashes
	switch {
	case s.null:
		return slashSample{}, errors.New("the proof feed could not measure its slashes section (null)")
	case s.v.Events.null:
		return slashSample{}, errors.New("the proof feed could not measure slashes.events (null)")
	case s.v.Total.null:
		return slashSample{}, errors.New("the proof feed could not measure slashes.total_udndr (null)")
	}
	return slashSample{At: *p.Refresh.Generated, Events: s.v.Events.n, Total: s.v.Total.n}, nil
}

// checkProof is the proof check: the age of the feed's snapshot.
func (a *app) checkProof(ctx context.Context, st *alertState, v chainView) checkResult {
	planned, why := a.stopPlanned(v)
	feed, err := readFeed[proofFeed](ctx, a, a.cfg.proof)
	var age int64
	var reading slashSample
	if err == nil {
		if age, err = a.proofAge(feed); err == nil {
			reading, err = slashReading(feed)
		}
	}
	if err != nil {
		if planned {
			return checkResult{Note: why + "; the proof feed was not read (" + clean(err.Error(), 160) + ")"}
		}
		return checkResult{Err: err}
	}
	st.Slashes = recordSlashes(st.Slashes, reading, int64(a.cfg.slashWinH)*3600)
	slashNote, findings := a.slashBurst(st.Slashes)
	note := fmt.Sprintf("snapshot %d s old (limit %d s)", age, a.cfg.proofMaxS)
	switch {
	case age <= int64(a.cfg.proofMaxS):
		note += ", fresh"
	case planned:
		note += ", old: " + why
	default:
		note += ", old"
		findings = append(findings, a.staleFinding(feed, age))
	}
	result := checkResult{Note: note + "; " + slashNote, Findings: findings}
	/*
	*/
	return result
}

// staleFinding is the alert of an old snapshot. The reason the feed gives for its failing builds is not quoted.
func (a *app) staleFinding(p proofFeed, age int64) finding {
	text := fmt.Sprintf("The proof feed serves a snapshot built %d min ago (limit %d s). Its jobs, audits, held funds and slashes are old.",
		age/60, a.cfg.proofMaxS)
	fp := "old"
	if r := p.Refresh; r.Current != nil && !*r.Current {
		text += " Its refresh is failing since " + atMinute(r.FailingSince) + "."
		fp = "old, refresh failing"
	}
	return finding{Key: "proof-stale", Fingerprint: fp, Text: text,
		Read: fmt.Sprintf("curl -s %s (refresh.snapshot_generated_at, refresh.current)", a.cfg.proof)}
}
